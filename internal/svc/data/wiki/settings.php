<?php
// Written by the orchestration server. Your own settings belong in own-settings.php beside it.
if ( !defined( 'MEDIAWIKI' ) ) {
	exit;
}
$orch = json_decode( file_get_contents( '/etc/mediawiki/orchestration.json' ), true, 32, JSON_THROW_ON_ERROR );
$orchKeys = json_decode( file_get_contents( '/etc/mediawiki/keys.json' ), true, 32, JSON_THROW_ON_ERROR );
$wgOrchestrationLDAP = $orch['ldap'] ?? null;

$wgSitename = $orch['title'] ?? 'Intranet';
$wgMetaNamespace = 'Project';
$wgServer = $orch['url'];
$wgForceHTTPS = true;
$wgScriptPath = '/w';
$wgArticlePath = '/wiki/$1';
$wgUsePathInfo = true;
$wgResourceBasePath = $wgScriptPath;
$wgLanguageCode = 'en';
$wgLocaltimezone = ini_get( 'date.timezone' ) ?: 'UTC';
$wgPingback = false;

$wgDBtype = 'mysql';
$wgDBserver = 'localhost';
$wgDBname = 'wiki';
$wgDBuser = 'www-data';
$wgDBpassword = '';
$wgDBTableOptions = 'ENGINE=InnoDB, DEFAULT CHARSET=binary';
$wgDBerrorLog = '/var/log/mediawiki/database.log';
$wgSecretKey = $orchKeys['secret'];
$wgUpgradeKey = $orchKeys['upgrade'];
$wgAuthenticationTokenVersion = '1';

// The command line and the web server have to see the same cache, and APCu is not shared.
$wgMainCacheType = CACHE_DB;
$wgSessionCacheType = CACHE_DB;
$wgCacheDirectory = '/var/lib/mediawiki/cache';
$wgJobRunRate = 0; // mediawiki-jobrunner.service does them

// ---- files ----
$wgEnableUploads = true;
$wgUploadDirectory = '/var/lib/mediawiki/images';
$wgUploadPath = '/w/img_auth.php';
$wgFileExtensions = [ 'png', 'gif', 'jpg', 'jpeg', 'webp', 'svg', 'pdf', 'txt', 'csv', 'docx', 'xlsx', 'pptx', 'odt', 'ods', 'odp', 'zip' ];
$wgMaxUploadSize = 100 * 1024 * 1024;
$wgUseImageMagick = true;
$wgImageMagickConvertCommand = '/usr/bin/convert';
$wgSVGConverter = 'rsvg';
$wgUseInstantCommons = false;

// ---- who may do what ----
// The groups of the LDAP server give everybody one or more of these: reader, editor, sysop.
$wgGroupPermissions['editor'] = [ 'read' => true ] + $wgGroupPermissions['user'];
$wgGroupPermissions['reader'] = [ 'read' => true ];
$wgGroupPermissions['user'] = [];
$wgGroupPermissions['autoconfirmed'] = [];
$wgGroupPermissions['editor']['autoconfirmed'] = true;
$wgGroupPermissions['editor']['editsemiprotected'] = true;
foreach ( $wgGroupPermissions as $g => $_ ) {
	$wgGroupPermissions[$g]['createaccount'] = false;
}
foreach ( [ 'edit', 'createpage', 'createtalk', 'createaccount' ] as $r ) {
	$wgGroupPermissions['*'][$r] = false;
}
$wgGroupPermissions['*']['read'] = !empty( $orch['open'] );
$wgGroupPermissions['*']['autocreateaccount'] = true;
$wgReservedUsernames[] = 'Orchestration server';
$wgEnableBotPasswords = false;
$wgPasswordResetRoutes = [];
unset( $wgAuthManagerAutoConfig['primaryauth'][MediaWiki\Auth\TemporaryPasswordPrimaryAuthenticationProvider::class] );
$wgHiddenPrefs[] = 'realname';

// The container can't send mail.
$wgEnableEmail = false;
$wgEnableUserEmail = false;

// ---- looks and tools ----
$wgDefaultSkin = 'vector-2022';
wfLoadSkins( [ 'Vector', 'MonoBook', 'Timeless', 'MinervaNeue' ] );
wfLoadExtensions( [ 'CategoryTree', 'Cite', 'CodeEditor', 'ImageMap', 'InputBox', 'MultimediaViewer', 'Nuke', 'PageImages', 'ParserFunctions', 'PdfHandler', 'ReplaceText', 'SyntaxHighlight_GeSHi',
	'TemplateData', 'TextExtracts', 'VisualEditor', 'WikiEditor', 'OrchestrationServer' ] );
$wgPygmentizePath = '/usr/bin/pygmentize';
$wgPdfProcessor = '/usr/bin/gs';
$wgPdfPostProcessor = '/usr/bin/convert';
$wgPdfInfo = '/usr/bin/pdfinfo';
$wgPdftoText = '/usr/bin/pdftotext';
$wgVisualEditorAvailableNamespaces = [ 'Project' => true ];
$wgVisualEditorShowBetaWelcome = false;
$wgPFEnableStringFunctions = true;

require '/etc/mediawiki/own-settings.php';
