<?php
namespace MediaWiki\Extension\OrchestrationServer;

use MediaWiki\MediaWikiServices;
use MediaWiki\Session\SessionManager;
use MediaWiki\User\User;
use RuntimeException;

/** The LDAP server of the orchestration server. Every method throws RuntimeException when it does not answer. */
class Directory {
	/** The local administrator, who is not in the directory. */
	public const LOCAL = 'Localadmin';

	/** What each choice on the orchestration server means here. */
	private const RIGHTS = [
		'Reader' => [ 'reader' ],
		'Editor' => [ 'reader', 'editor' ],
		'Administrator' => [ 'reader', 'editor', 'sysop', 'interface-admin' ],
	];

	public function __construct( private array $c ) {
	}

	public static function get(): ?self {
		global $wgOrchestrationLDAP;
		return $wgOrchestrationLDAP ? new self( $wgOrchestrationLDAP ) : null;
	}

	/** The wiki writes j_smith as "J smith". This is the way back. */
	public static function uid( string $name ): string {
		return strtolower( str_replace( ' ', '_', $name ) );
	}

	/** The name in the wiki, or null when the wiki can't have it or would confuse it with another one. */
	public static function wikiName( string $uid ): ?string {
		$utils = MediaWikiServices::getInstance()->getUserNameUtils();
		$name = $utils->getCanonical( $uid );
		return $name !== false && $name !== self::LOCAL && $utils->isUsable( $name ) && self::uid( $name ) === $uid ? $name : null;
	}

	private function open() {
		// These two count only for connections that are made after them.
		ldap_set_option( null, LDAP_OPT_X_TLS_CACERTFILE, '/etc/ssl/certs/ca-certificates.crt' );
		ldap_set_option( null, LDAP_OPT_X_TLS_REQUIRE_CERT, LDAP_OPT_X_TLS_DEMAND );
		$l = ldap_connect( $this->c['uri'] );
		foreach ( [ LDAP_OPT_PROTOCOL_VERSION => 3, LDAP_OPT_REFERRALS => 0, LDAP_OPT_NETWORK_TIMEOUT => 5, LDAP_OPT_TIMELIMIT => 15 ] as $k => $v ) {
			ldap_set_option( $l, $k, $v );
		}
		return $l;
	}

	private function bind( $l, string $dn, string $password ): bool {
		// Without a password LDAP would take this for an anonymous sign-in.
		if ( $password === '' || str_contains( $password, "\0" ) ) {
			return false;
		}
		if ( @ldap_bind( $l, $dn, $password ) ) {
			return true;
		}
		// Wrong password, no such account, account without a password, account that is off
		if ( in_array( ldap_errno( $l ), [ 49, 32, 48, 53 ], true ) ) {
			return false;
		}
		throw new RuntimeException( 'the LDAP server does not answer: ' . ldap_error( $l ) );
	}

	/** Tells whether this is the password of that person. */
	public function check( string $uid, string $password ): bool {
		if ( !preg_match( '/^[a-z][a-z0-9._-]{0,30}$/D', $uid ) ) {
			return false;
		}
		$l = $this->open();
		$ok = $this->bind( $l, 'uid=' . ldap_escape( $uid, '', LDAP_ESCAPE_DN ) . ',ou=people,' . $this->c['base'], $password );
		@ldap_unbind( $l );
		return $ok;
	}

	/** Everybody who is not switched off, by user name. With $uid only that one. */
	public function people( ?string $uid = null ): array {
		$l = $this->open();
		if ( !$this->bind( $l, $this->c['user'], $this->c['password'] ) ) {
			throw new RuntimeException( 'the LDAP server refuses the account of the wiki' );
		}
		$filter = $uid === null ? '(objectClass=posixAccount)' : '(&(objectClass=posixAccount)(uid=' . ldap_escape( $uid, '', LDAP_ESCAPE_FILTER ) . '))';
		$people = [];
		$cookie = '';
		do {
			$r = @ldap_search( $l, 'ou=people,' . $this->c['base'], $filter, [ 'uid', 'cn', 'mail', 'memberof', 'pwdaccountlockedtime' ], 0, 0, 15, LDAP_DEREF_NEVER,
				[ [ 'oid' => LDAP_CONTROL_PAGEDRESULTS, 'value' => [ 'size' => 500, 'cookie' => $cookie ] ] ] );
			if ( !$r || !ldap_parse_result( $l, $r, $code, $dn, $why, $ref, $controls ) || $code !== 0 ) {
				throw new RuntimeException( 'the LDAP server does not list its accounts: ' . ldap_error( $l ) );
			}
			$list = ldap_get_entries( $l, $r );
			for ( $i = 0; $i < $list['count']; $i++ ) {
				$e = $list[$i];
				// This is how the directory marks an account that an administrator switched off.
				if ( ( $e['pwdaccountlockedtime'][0] ?? '' ) === '000001010000Z' ) {
					continue;
				}
				$groups = [];
				for ( $j = 0; $j < ( $e['memberof']['count'] ?? 0 ); $j++ ) {
					$groups[] = strtolower( $e['memberof'][$j] );
				}
				$people[$e['uid'][0]] = [ 'name' => $e['cn'][0] ?? '', 'mail' => $e['mail'][0] ?? '', 'groups' => $this->rights( $groups ) ];
			}
			$cookie = $controls[LDAP_CONTROL_PAGEDRESULTS]['value']['cookie'] ?? '';
		} while ( $cookie !== '' );
		@ldap_unbind( $l );
		return $people;
	}

	/** The groups in the wiki that somebody gets from those in the directory. */
	private function rights( array $dns ): array {
		$out = [];
		foreach ( $this->c['rights'] as [ 'group' => $group, 'profile' => $profile ] ) {
			if ( in_array( strtolower( "cn=$group,ou=groups," . $this->c['base'] ), $dns, true ) ) {
				$out = array_merge( $out, self::RIGHTS[$profile] );
			}
		}
		return array_values( array_unique( $out ) );
	}

	/** Gives an account of the wiki what the directory says. Without a person it loses everything and is signed out. */
	public static function apply( User $user, ?array $person ): void {
		$m = MediaWikiServices::getInstance()->getUserGroupManager();
		$have = array_intersect( $m->getUserGroups( $user ), self::RIGHTS['Administrator'] );
		$want = $person['groups'] ?? [];
		foreach ( array_diff( $have, $want ) as $g ) {
			$m->removeUserFromGroup( $user, $g );
		}
		foreach ( array_diff( $want, $have ) as $g ) {
			$m->addUserToGroup( $user, $g );
		}
		if ( $person && ( $user->getRealName() !== $person['name'] || $user->getEmail() !== $person['mail'] ) ) {
			$user->setRealName( $person['name'] );
			$user->setEmail( $person['mail'] );
			$user->saveSettings();
		}
		if ( $have && !$want ) {
			SessionManager::singleton()->invalidateSessionsForUser( $user );
		}
	}

	/** Brings all accounts of the wiki up to date. Returns how many people may use it. */
	public static function sync(): int {
		$d = self::get();
		$people = $d ? $d->people() : [];
		$s = MediaWikiServices::getInstance();
		$names = $s->getConnectionProvider()->getPrimaryDatabase()->newSelectQueryBuilder()->select( 'user_name' )->from( 'user' )->caller( __METHOD__ )->fetchFieldValues();
		foreach ( $names as $name ) {
			if ( $name === self::LOCAL || !$s->getUserNameUtils()->isUsable( $name ) ) {
				continue;
			}
			$user = $s->getUserFactory()->newFromName( $name );
			if ( $user && !$user->isSystemUser() ) {
				self::apply( $user, $people[self::uid( $name )] ?? null );
			}
		}
		return count( array_filter( $people, static fn ( $p ) => (bool)$p['groups'] ) );
	}
}
