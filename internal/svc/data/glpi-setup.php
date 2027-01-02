<?php
// Sets up GLPI for the orchestration server. Runs as the user of the web
// server, reads JSON, and can run again at any time. Only what is given is changed.
chdir('/usr/share/glpi');
require 'vendor/autoload.php';
$in = json_decode(stream_get_contents(STDIN), true, 32, JSON_THROW_ON_ERROR);
$kernel = new Glpi\Kernel\Kernel(); // GLPI itself looks for this name
$kernel->boot();
Session::setPath();
Session::start();
Session::initEntityProfiles(0);
$_SESSION['glpicronuserrunning'] = 'orchestration';
Session::loadLanguage('en_US');

function stop(string $why): never
{
    echo "FAILED $why\n";
    exit(1);
}

// keep adds an item or changes the one that the condition finds.
function keep(string $class, array $find, array $set): int
{
    $x = new $class();
    if ($x->getFromDBByCrit($find)) {
        $x->update(['id' => $x->getID()] + $set) || stop("GLPI refused to change $class");
    } else {
        $x->add($set + $find) || stop("GLPI refused to add $class");
    }
    return (int) $x->getID();
}

const SUPER_ADMIN = 4;

// account makes a user of GLPI itself with full rights.
function account(string $name, string $password, string $comment): int
{
    $u = new User();
    $set = ['password' => $password, 'password2' => $password, 'is_active' => 1, 'is_deleted' => 0, 'authtype' => Auth::DB_GLPI, 'auths_id' => 0, 'comment' => $comment];
    if ($u->getFromDBbyName($name)) {
        if (Auth::checkPassword($password, (string) $u->fields['password'])) {
            unset($set['password'], $set['password2']); // GLPI refuses the same one again
        }
        $u->update(['id' => $u->getID()] + $set) || stop("GLPI refused the password of $name");
    } else {
        $u->add(['name' => $name, 'profiles_id' => SUPER_ADMIN, '_profiles_id' => SUPER_ADMIN, '_entities_id' => 0, '_is_recursive' => 1] + $set) || stop("GLPI refused to add $name");
    }
    // Checked at once: GLPI has rules of its own for passwords.
    $u->getFromDB($u->getID());
    Auth::checkPassword($password, $u->fields['password']) || stop("GLPI did not take the password of $name");
    $p = new Profile_User();
    if (!$p->getFromDBByCrit(['users_id' => $u->getID(), 'profiles_id' => SUPER_ADMIN, 'entities_id' => 0])) {
        $p->add(['users_id' => $u->getID(), 'profiles_id' => SUPER_ADMIN, 'entities_id' => 0, 'is_recursive' => 1]);
    } elseif (!$p->fields['is_recursive']) {
        $p->update(['id' => $p->getID(), 'is_recursive' => 1]);
    }
    return (int) $u->getID();
}

$first = !empty($in['first']);
if (!empty($in['url'])) {
    Config::setConfigurationValues('core', ['url_base' => $in['url'], 'url_base_api' => $in['url'] . '/api.php/v1']);
}
if ($first) {
    Config::setConfigurationValues('core', [
        'enable_api' => 1,
        'enable_api_login_credentials' => 1,
        // Phones that scan labels stay signed in for a month.
        'login_remember_time' => 30 * 86400,
    ]);
    $t = new CronTask();
    foreach ($t->find(['mode' => CronTask::MODE_INTERNAL]) as $row) {
        $t->update(['id' => $row['id'], 'mode' => CronTask::MODE_EXTERNAL]);
    }
}
if (!empty($in['admin'])) {
    account($in['admin']['user'], $in['admin']['password'], 'The saved local login. Its password is in the notes of this service on the orchestration server.');
}
if (!empty($in['api'])) {
    account($in['api']['user'], $in['api']['password'], 'The orchestration server sends the inventory with this account.');
    keep(APIClient::class, ['name' => 'Orchestration Server'], [
        'is_active' => 1, 'entities_id' => 0, 'is_recursive' => 1, 'ipv4_range_start' => $in['api']['address'], 'ipv4_range_end' => $in['api']['address'], 'app_token' => $in['api']['token'],
    ]);
    // The entry of a new GLPI lets only programs in the container itself in.
}
if ($first) {
    // Everybody knows the passwords of these four.
    $u = new User();
    foreach (['glpi', 'tech', 'normal', 'post-only'] as $name) {
        if ($u->getFromDBbyName($name)) {
            $new = bin2hex(random_bytes(24)) . 'aA1-';
            $u->update(['id' => $u->getID(), 'is_active' => 0, 'password' => $new, 'password2' => $new]);
            $u->getFromDB($u->getID());
            $u->fields['is_active'] && stop("the standard account $name could not be switched off");
        }
    }
}
if (array_key_exists('wiki', $in)) {
    // A link from each machine to its page in the wiki of the orchestration server.
    $l = new Link();
    if ($in['wiki']) {
        $id = keep(Link::class, ['name' => 'Page in the wiki'], ['link' => $in['wiki'] . '/wiki/[NAME]', 'entities_id' => 0, 'is_recursive' => 1, 'open_window' => 1]);
        foreach (['Computer', 'NetworkEquipment', 'Printer'] as $type) {
            keep(Link_Itemtype::class, ['links_id' => $id, 'itemtype' => $type], []);
        }
    } elseif ($l->getFromDBByCrit(['name' => 'Page in the wiki'])) {
        $l->delete(['id' => $l->getID()], true);
    }
}
if (array_key_exists('ldap', $in)) {
    $l = $in['ldap'];
    $name = 'Orchestration Server';
    if (!$l) {
        $a = new AuthLDAP();
        if ($a->getFromDBByCrit(['name' => $name])) {
            $a->update(['id' => $a->getID(), 'is_active' => 0, 'rootdn_passwd' => '']);
        }
    } else {
        $id = keep(AuthLDAP::class, ['name' => $name], [
            'host' => 'ldaps://' . $l['host'], 'port' => 636, 'basedn' => $l['base'], 'rootdn' => $l['user'], 'rootdn_passwd' => $l['password'], 'use_bind' => 1, 'is_active' => 1, 'is_default' => 1,
            'login_field' => 'uid', 'sync_field' => 'entryuuid', 'condition' => '(objectClass=posixAccount)',
            'realname_field' => 'sn', 'firstname_field' => 'givenname', 'email1_field' => 'mail', 'phone_field' => 'telephonenumber',
            'group_search_type' => AuthLDAP::GROUP_SEARCH_GROUP, 'group_condition' => '(objectClass=groupOfMembers)', 'group_member_field' => 'member', 'use_dn' => 1, 'can_support_pagesize' => 1, 'pagesize' => 500, 'ldap_maxlimit' => 5000,
        ]);
        AuthLDAP::testLDAPConnection($id) || stop('GLPI can\'t sign in to the LDAP server');
        // Rights come only from the groups, not from GLPI's own rule that lets everybody in.
        $r = new RuleRight();
        foreach ($r->find(['sub_type' => 'RuleRight', 'uuid' => 'glpi_rule_right_root']) as $row) {
            $r->update(['id' => $row['id'], 'is_active' => 0]);
        }
        foreach ($r->find(['sub_type' => 'RuleRight', ['uuid' => ['LIKE', 'orchestration-%']]]) as $row) {
            $r->delete(['id' => $row['id']], true);
        }
        // The last rule decides which profile somebody in several groups starts with.
        foreach ($l['rights'] as ['group' => $group, 'profile' => $profile]) {
            $p = new Profile();
            $p->getFromDBByCrit(['name' => $profile]) || stop("GLPI has no profile named $profile");
            $rule = $r->add(['sub_type' => 'RuleRight', 'uuid' => "orchestration-$group", 'name' => "LDAP group $group", 'description' => 'Set on the orchestration server', 'match' => 'AND', 'is_active' => 1, 'entities_id' => 0, 'is_recursive' => 1]) || stop('GLPI refused a rule');
            $rule = (int) $r->getID();
            (new RuleCriteria())->add(['rules_id' => $rule, 'criteria' => 'LDAP_SERVER', 'condition' => Rule::PATTERN_IS, 'pattern' => $id]);
            (new RuleCriteria())->add(['rules_id' => $rule, 'criteria' => 'memberof', 'condition' => Rule::PATTERN_IS, 'pattern' => "cn=$group,ou=groups," . $l['base']]);
            foreach (['entities_id' => 0, 'profiles_id' => $p->getID(), 'is_recursive' => 1, '_profiles_id_default' => $p->getID()] as $field => $value) {
                (new RuleAction())->add(['rules_id' => $rule, 'action_type' => 'assign', 'field' => $field, 'value' => $value]);
            }
        }
    }
}
echo "DONE\n";
