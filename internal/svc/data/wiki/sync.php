<?php
// Runs every few minutes: whoever was removed from the directory, switched off or moved to other groups
// does not keep the old rights until the next sign-in.
use MediaWiki\Extension\OrchestrationServer\Directory;
use MediaWiki\Maintenance\Maintenance;

class OrchestrationSync extends Maintenance {
	public function execute() {
		try {
			Directory::sync();
		} catch ( RuntimeException $e ) {
			$this->output( $e->getMessage() . ". Everybody keeps the rights until it answers again.\n" );
		}
	}
}
$maintClass = OrchestrationSync::class;
