<?php
// Writes all pages as plain web pages with their files into one ZIP file, which opens without MediaWiki.
use MediaWiki\Extension\OrchestrationServer\Directory;
use MediaWiki\Maintenance\Maintenance;
use MediaWiki\Parser\ParserOptions;
use MediaWiki\Title\Title;

class OrchestrationCopy extends Maintenance {
	private ZipArchive $zip;
	private string $dir;
	/** Title => name of its file */
	private array $pages = [];
	/** Path of an uploaded file => true */
	private array $files = [];

	public function __construct() {
		parent::__construct();
		$this->addArg( 'file', 'The ZIP file' );
	}

	/** A name that every file system takes, and that only this title has. */
	private static function name( string $title ): string {
		return substr( trim( preg_replace( '/[^A-Za-z0-9.-]+/', '-', $title ), '-.' ), 0, 80 ) . '-' . substr( md5( $title ), 0, 6 ) . '.html';
	}

	/** Adds an uploaded file or a smaller picture of it, and returns where it is in the copy. */
	private function file( string $path ): ?string {
		$real = realpath( $this->dir . '/' . $path );
		if ( $real === false || !str_starts_with( $real, $this->dir . '/' ) || !is_file( $real ) ) {
			return null;
		}
		if ( !isset( $this->files[$path] ) ) {
			$this->zip->addFile( $real, "files/$path" );
			$this->zip->setCompressionName( "files/$path", ZipArchive::CM_STORE );
			$this->files[$path] = true;
		}
		return '../files/' . implode( '/', array_map( 'rawurlencode', explode( '/', $path ) ) );
	}

	/** Points an address of the wiki to the copy. */
	private function address( string $url ): string {
		$server = $this->getConfig()->get( 'Server' );
		$url = html_entity_decode( $url, ENT_QUOTES | ENT_HTML5 );
		$at = str_starts_with( $url, "$server/" ) ? substr( $url, strlen( $server ) ) : $url;
		[ $at, $part ] = explode( '#', $at, 2 ) + [ 1 => null ];
		if ( str_starts_with( $at, '/w/img_auth.php/' ) ) {
			$at = $this->file( rawurldecode( explode( '?', substr( $at, 16 ) )[0] ) ) ?? $server . $at;
		} elseif ( str_starts_with( $at, '/wiki/' ) ) {
			$t = Title::newFromText( rawurldecode( explode( '?', substr( $at, 6 ) )[0] ) );
			$at = $t && isset( $this->pages[$t->getPrefixedText()] ) ? $this->pages[$t->getPrefixedText()] : $server . $at;
		} elseif ( str_starts_with( $at, '/' ) && !str_starts_with( $at, '//' ) ) {
			$at = $server . $at;
		}
		return htmlspecialchars( $part === null ? $at : "$at#$part" );
	}

	private function html( string $title, string $body, string $up ): string {
		$site = htmlspecialchars( $this->getConfig()->get( 'Sitename' ) );
		$title = htmlspecialchars( $title );
		return "<!DOCTYPE html>\n<html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width\"><title>$title - $site</title><link rel=\"stylesheet\" href=\"{$up}style.css\"></head>\n" .
			"<body><nav><a href=\"{$up}index.html\">$site, all pages</a></nav><main><h1>$title</h1>\n$body\n</main></body></html>\n";
	}

	public function execute() {
		$s = $this->getServiceContainer();
		$this->dir = realpath( $this->getConfig()->get( 'UploadDirectory' ) );
		$out = $this->getArg( 0 );
		@unlink( "$out.new" );
		$this->zip = new ZipArchive();
		$this->zip->open( "$out.new", ZipArchive::CREATE | ZipArchive::EXCL ) === true || $this->fatalError( 'FAILED the file could not be made' );
		$titles = [];
		$rows = $this->getReplicaDB()->newSelectQueryBuilder()->select( [ 'page_namespace', 'page_title' ] )->from( 'page' )
			->where( [ 'page_namespace' => [ NS_MAIN, NS_TALK, NS_PROJECT, NS_FILE, NS_HELP, NS_CATEGORY ], 'page_is_redirect' => 0 ] )->caller( __METHOD__ )->fetchResultSet();
		foreach ( $rows as $r ) {
			$t = Title::makeTitle( (int)$r->page_namespace, $r->page_title );
			$titles[] = $t;
			$this->pages[$t->getPrefixedText()] = self::name( $t->getPrefixedText() );
		}
		// Files that no page shows come along, too.
		foreach ( $this->getReplicaDB()->newSelectQueryBuilder()->select( 'img_name' )->from( 'image' )->caller( __METHOD__ )->fetchFieldValues() as $n ) {
			$f = $s->getRepoGroup()->getLocalRepo()->newFile( $n );
			$f && $this->file( $f->getRel() );
		}
		$options = ParserOptions::newFromUser( $s->getUserFactory()->newFromName( Directory::LOCAL ) );
		$lists = [];
		foreach ( $titles as $i => $t ) {
			$name = $t->getPrefixedText();
			$p = $s->getWikiPageFactory()->newFromTitle( $t );
			$o = $p->getParserOutput( $options, null, true );
			$body = $o ? $o->runOutputPipeline( $options, [ 'enableSectionEditLinks' => false, 'allowTOC' => true ] )->getContentHolderText() : '';
			if ( $t->getNamespace() === NS_FILE ) {
				$f = $s->getRepoGroup()->getLocalRepo()->newFile( $t );
				$body = '<p><a href="' . htmlspecialchars( $f->getUrl() ) . '">' . htmlspecialchars( $t->getText() ) . "</a></p>\n$body";
			}
			$body = preg_replace_callback( '/(<[^>]*?\s(?:href|src))="([^"]*)"/', fn ( $m ) => $m[1] . '="' . $this->address( $m[2] ) . '"', $body );
			$body = preg_replace( '/<form\b.*?<\/form>/s', '', $body );
			$body = preg_replace( '/\ssrcset="[^"]*"/', '', $body );
			$cats = array_map( static fn ( $c ) => strtr( $c, '_', ' ' ), $o ? $o->getCategoryNames() : [] );
			if ( $cats ) {
				$body .= "\n<p class=\"cats\">Categories: " . htmlspecialchars( implode( ', ', $cats ) ) . '</p>';
			}
			$this->zip->addFromString( 'pages/' . $this->pages[$name], $this->html( $name, $body . "\n<p class=\"cats\">Last change: " . wfTimestamp( TS_ISO_8601, $p->getTimestamp() ) . '</p>', '../' ) );
			$lists[$t->getNsText() === '' ? 'Pages' : strtr( $t->getNsText(), '_', ' ' )][$t->getText()] = $this->pages[$name];
			if ( $i % 50 === 49 ) {
				echo 'STEP Writing all pages, ' . ( $i + 1 ) . ' of ' . count( $titles ) . "\n";
			}
		}
		$index = '<p>Copy of ' . date( 'Y-m-d H:i' ) . ', ' . count( $titles ) . ' pages. Links to what is not in it lead to the wiki.</p>';
		ksort( $lists );
		$lists = array_intersect_key( $lists, [ 'Pages' => 1 ] ) + $lists;
		foreach ( $lists as $space => $l ) {
			ksort( $l, SORT_FLAG_CASE | SORT_STRING );
			$index .= '<h2>' . htmlspecialchars( $space ) . "</h2>\n<ul>\n";
			foreach ( $l as $n => $f ) {
				$index .= "<li><a href=\"pages/$f\">" . htmlspecialchars( $n ) . "</a></li>\n";
			}
			$index .= "</ul>\n";
		}
		$this->zip->addFromString( 'index.html', $this->html( 'All pages', $index, '' ) );
		$this->zip->addFromString( 'style.css', "body{font:16px/1.6 system-ui,sans-serif;color:#202122;max-width:60em;margin:0 auto;padding:1em}a{color:#36c}img{max-width:100%;height:auto}table{border-collapse:collapse}th,td{border:1px solid #a2a9b1;padding:.3em .6em}th{background:#eaecf0}pre{background:#f8f9fa;border:1px solid #eaecf0;padding:1em;overflow:auto}figure{margin:1em 0}.cats,nav{color:#54595d;font-size:.9em}\n" );
		$this->zip->close() || $this->fatalError( 'FAILED the copy could not be written. Is the disk full?' );
		chmod( "$out.new", 0600 );
		rename( "$out.new", $out );
		echo 'NOTE ' . count( $titles ) . ' pages and ' . count( $this->files ) . " files\n";
	}
}
$maintClass = OrchestrationCopy::class;
