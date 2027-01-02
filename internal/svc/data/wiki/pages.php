<?php
// The pages that a new wiki starts with. Everybody can change them afterwards.
$new = static fn ( string $template, string $label, string $hint ) => "<inputbox>\ntype=create\nwidth=40\npreload=Template:New $template\nbuttonlabel=$label\nplaceholder=$hint\nbreak=no\nuseve=true\n</inputbox>";
return [
	'Help:Writing in this wiki' => "== Change a page ==\nPress '''Edit''' at the top, write as in a word processor, and press '''Save changes'''. '''Edit source''' shows the wiki's own notation instead.\n\n" .
		"Nothing gets lost: '''View history''' has every earlier version, and each can be brought back.\n\n" .
		"== Make a page ==\nUse one of the buttons on the [[Main Page]], or search for the name you want. When there is no such page, the search offers to create it.\n\n" .
		"== Pictures and documents ==\nDrag a picture into the editor, or use '''Insert''', '''Images and media'''. For PDF and Office files use [[Special:Upload]], up to 100 MB each.\n\n" .
		"== Link to GLPI ==\nThe number of a computer is at the end of its address in GLPI. This makes a link to the one with the number 3:\n" .
		"<pre><nowiki>{{GLPI|3}}</nowiki></pre>\nFor something else, add its kind: <code><nowiki>{{GLPI|12|ticket}}</nowiki></code> or <code><nowiki>{{GLPI|5|networkequipment}}</nowiki></code>.\n\n" .
		"== Sign-in ==\nYour account is the one for all services of this server. Its groups decide whether you can read, write or manage this wiki.",
	'Template:GLPI' => "<includeonly>{{#if:{{GLPI address}}|[{{GLPI address}}/front/{{{2|computer}}}.form.php?id={{{1}}} GLPI: {{{3|{{{2|computer}}} {{{1}}}}}}]|GLPI is not set up on the orchestration server}}</includeonly>" .
		"<noinclude>\nLinks to an entry in GLPI: <code><nowiki>{{GLPI|number|kind|text}}</nowiki></code>. Kind is computer when it is left out.\n</noinclude>",
	'Template:New guide' => "What is this for, and who needs it?\n\n== Before you start ==\n* \n\n== Steps ==\n# \n\n== If it does not work ==\n* \n\n[[Category:Guides]]",
	'Template:New machine' => "{| class=\"wikitable\"\n! Used for\n| \n|-\n! Place\n| \n|-\n! Responsible\n| \n|-\n! Address\n| \n|-\n! In GLPI\n| \n|}\n\n== Setup ==\n\n\n== Maintenance ==\n\n\n== Changes ==\n* \n\n[[Category:Machines]]",
	'Template:New meeting' => "{| class=\"wikitable\"\n! Date\n| \n|-\n! Present\n| \n|}\n\n== Topics ==\n* \n\n== Decisions ==\n* \n\n== To do ==\n{| class=\"wikitable\"\n! What !! Who !! Until\n|-\n| || || \n|}\n\n[[Category:Meetings]]",
	'Template:New note' => "\n",
	'Category:Guides' => 'How things are done here.',
	'Category:Machines' => 'Computers and devices, with what they are for and who looks after them.',
	'Category:Meetings' => 'Notes of meetings.',
	'MediaWiki:Sidebar' => "* navigation\n** mainpage|mainpage-description\n** Special:AllPages|All pages\n** recentchanges-url|recentchanges\n** Special:Upload|Upload a file\n** Help:Writing in this wiki|How to write\n* SEARCH\n* TOOLBOX\n* LANGUAGES",
	'MediaWiki:Common.css' => "/* The boxes on the main page */\n.mw-parser-output .mw-inputbox-centered { text-align: left; margin-bottom: 0.4em; }\n.mw-parser-output form.mw-inputbox-form-inline { justify-content: flex-start; }",
	// The last one, so that the pages it links to are there.
	'Main Page' => "__NOTOC__\nWelcome. This wiki keeps what everybody here should be able to find: how things work, who to ask, and what was decided.\n\n" .
		"== Write something ==\nEnter a name and press the button. The new page starts with fitting headings.\n" .
		$new( 'guide', 'New guide', 'How to connect the printer' ) . "\n" . $new( 'machine', 'New machine', 'Name of the computer or device' ) . "\n" .
		$new( 'meeting', 'New meeting notes', 'Meeting 2027-01-15' ) . "\n" . $new( 'note', 'New note', 'Any other page' ) . "\n\n" .
		"[[Help:Writing in this wiki|How to write in this wiki]]\n\n" .
		"== Find something ==\n* [[:Category:Guides|Guides]]\n* [[:Category:Machines|Machines]]\n* [[:Category:Meetings|Meetings]]\n* [[Special:AllPages|All pages]]\n* [[Special:RecentChanges|Recent changes]]\n\n" .
		"== Our services ==\n{{Server services}}",
];
