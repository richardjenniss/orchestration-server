<?php
namespace MediaWiki\Extension\OrchestrationServer;

use MediaWiki\Auth\AbstractPasswordPrimaryAuthenticationProvider;
use MediaWiki\Auth\AuthenticationRequest;
use MediaWiki\Auth\AuthenticationResponse;
use MediaWiki\Auth\PasswordAuthenticationRequest;
use MediaWiki\Logger\LoggerFactory;
use RuntimeException;
use StatusValue;

/** Checks the password with the LDAP server. Only the local administrator's is in the wiki. */
class SignIn extends AbstractPasswordPrimaryAuthenticationProvider {

	private function isLocal( ?string $name ): bool {
		return $name !== null && $this->userNameUtils->getCanonical( $name ) === Directory::LOCAL;
	}

	public function beginPrimaryAuthentication( array $reqs ) {
		$req = AuthenticationRequest::getRequestByClass( $reqs, PasswordAuthenticationRequest::class );
		if ( !$req || $req->username === null || $req->password === null || $this->isLocal( $req->username ) ) {
			return AuthenticationResponse::newAbstain();
		}
		$wrong = AuthenticationResponse::newFail( wfMessage( 'wrongpassword' ) );
		$typed = $this->userNameUtils->getCanonical( $req->username );
		$d = Directory::get();
		if ( !$d || $typed === false ) {
			return $wrong;
		}
		$uid = Directory::uid( $typed );
		try {
			if ( !$d->check( $uid, $req->password ) ) {
				return $wrong;
			}
			$person = $d->people( $uid )[$uid] ?? null;
		} catch ( RuntimeException $e ) {
			LoggerFactory::getInstance( 'orchestration' )->error( $e->getMessage() );
			return AuthenticationResponse::newFail( wfMessage( 'orchestration-down' ) );
		}
		if ( !$person || !$person['groups'] ) {
			return AuthenticationResponse::newFail( wfMessage( 'orchestration-norights' ) );
		}
		$name = Directory::wikiName( $uid );
		return $name === null ? AuthenticationResponse::newFail( wfMessage( 'orchestration-badname' ) ) : AuthenticationResponse::newPass( $name );
	}

	public function postAuthentication( $user, AuthenticationResponse $response ) {
		if ( $response->status !== AuthenticationResponse::PASS || !$user || $user->getName() === Directory::LOCAL ) {
			return;
		}
		try {
			$uid = Directory::uid( $user->getName() );
			Directory::apply( $user, Directory::get()?->people( $uid )[$uid] ?? null );
		} catch ( RuntimeException $e ) {
			// The timer does it within a few minutes.
			LoggerFactory::getInstance( 'orchestration' )->error( $e->getMessage() );
		}
	}

	public function testUserExists( $username, $flags = \Wikimedia\Rdbms\IDBAccessObject::READ_NORMAL ) {
		return false;
	}

	public function providerAllowsPropertyChange( $property ) {
		return !in_array( $property, [ 'realname', 'emailaddress' ], true );
	}

	public function providerAllowsAuthenticationDataChange( AuthenticationRequest $req, $checkData = true ) {
		// A password in the wiki would be a second way in, past the directory. The setup changes that of the local one.
		if ( $req instanceof PasswordAuthenticationRequest && !( $this->isLocal( $req->username ) && defined( 'ORCHESTRATION_SETUP' ) ) ) {
			return StatusValue::newFatal( 'orchestration-elsewhere' );
		}
		return StatusValue::newGood( 'ignored' );
	}

	public function providerChangeAuthenticationData( AuthenticationRequest $req ) {
	}

	public function accountCreationType() {
		return self::TYPE_NONE;
	}

	public function beginPrimaryAccountCreation( $user, $creator, array $reqs ) {
		return AuthenticationResponse::newAbstain();
	}
}
