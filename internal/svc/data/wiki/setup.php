<?php
// Sets up the wiki for the orchestration server. Reads JSON, and can run again at any time.
use MediaWiki\CommentStore\CommentStoreComment;
use MediaWiki\Extension\OrchestrationServer\Directory;
use MediaWiki\Maintenance\Maintenance;
use MediaWiki\Revision\SlotRecord;
use MediaWiki\Title\Title;
use MediaWiki\User\User;

const ORCHESTRATION_SETUP = true;

class OrchestrationSetup extends Maintenance {
	private User $by;

	private function stop( string $why ): never {
		echo "FAILED $why\n";
		exit( 1 );
	}

	/** Writes a page. Without $always only when it does not exist. */
	private function page( string $title, string $text, bool $always ): void {
		$t = Title::newFromText( $title ) ?? $this->stop( "the wiki can't have a page named $title" );
		$p = $this->getServiceContainer()->getWikiPageFactory()->newFromTitle( $t );
		$text = trim( $text );
		if ( $p->exists() && ( !$always || $p->getContent()?->getText() === $text ) ) {
			return;
		}
		$u = $p->newPageUpdater( $this->by )->setContent( SlotRecord::MAIN, $this->getServiceContainer()->getContentHandlerFactory()->getContentHandler( $t->getContentModel() )->unserializeContent( $text ) );
		$u->saveRevision( CommentStoreComment::newUnsavedComment( 'Written by the orchestration server' ), EDIT_SUPPRESS_RC );
		$u->wasSuccessful() || $this->stop( "the page $title could not be written" );
	}

	private function admin( string $password ): void {
		$s = $this->getServiceContainer();
		$u = $s->getUserFactory()->newFromName( Directory::LOCAL );
		if ( !$u->isRegistered() ) {
			$u->addToDatabase()->isOK() || $this->stop( 'the local administrator could not be added' );
		}
		$stored = fn () => $s->getPasswordFactory()->newFromCiphertext( $this->getPrimaryDB()->newSelectQueryBuilder()->select( 'user_password' )->from( 'user' )->where( [ 'user_id' => $u->getId() ] )->caller( __METHOD__ )->fetchField() ?: null );
		if ( !$stored()->verify( $password ) ) {
			$st = $u->changeAuthenticationData( [ 'username' => $u->getName(), 'password' => $password, 'retype' => $password ] );
			if ( !$st->isGood() || !$stored()->verify( $password ) ) {
				$this->stop( 'the wiki did not take the password of the local administrator' );
			}
		}
		foreach ( [ 'reader', 'editor', 'sysop', 'bureaucrat', 'interface-admin' ] as $g ) {
			$s->getUserGroupManager()->addUserToGroup( $u, $g );
		}
	}

	public function execute() {
		$in = json_decode( stream_get_contents( STDIN ), true, 32, JSON_THROW_ON_ERROR );
		$this->by = User::newSystemUser( 'Orchestration server', [ 'steal' => true ] ) ?? $this->stop( 'the account for the pages of this server could not be added' );
		$this->admin( $in['password'] );

		$note = "<noinclude>\n''The orchestration server writes this page. What you change here is lost when its settings change.''\n</noinclude>";
		$links = '';
		foreach ( $in['links'] as $l ) {
			$links .= "* '''[{$l['url']} {$l['name']}]''': {$l['about']}\n";
		}
		$this->page( 'Template:Server services', $links . $note, true );
		$this->page( 'Template:GLPI address', ( $in['glpi'] ?? '' ) . $note, true );
		if ( $in['first'] ) {
			foreach ( require __DIR__ . '/pages.php' as $title => $text ) {
				// The installer makes a main page of its own.
				$this->page( $title, $text, $title === 'Main Page' );
			}
		}
		try {
			$n = Directory::sync();
		} catch ( RuntimeException $e ) {
			$this->stop( 'the wiki can\'t use the LDAP server: ' . $e->getMessage() );
		}
		if ( $this->getConfig()->get( 'OrchestrationLDAP' ) ) {
			echo "NOTE $n people of the LDAP server may use the wiki\n";
		}
		echo "DONE\n";
	}
}
$maintClass = OrchestrationSetup::class;
