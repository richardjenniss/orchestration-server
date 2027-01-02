# Sets up Wazuh from the inside. Reads JSON: admin {user, password}, ldap or null
# {host, base, user, password, rights [{group, profile}]}.
import base64
import glob
import json
import os
import re
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.request

import yaml

IDX = '/etc/wazuh-indexer'
SEC = IDX + '/wazuh-indexer-security'
HOME = '/usr/share/wazuh-indexer'
ROLE = 'orchestration_read_only'
RULE = 'orchestration-server-'


def fail(why):
    print('FAILED ' + why)
    sys.exit(1)


def call(url, method='GET', body=None, ctx=None, user=None, token=None):
    """Returns the status and the answer. A status of 0 means no answer."""
    r = urllib.request.Request(url, method=method, data=None if body is None else json.dumps(body).encode())
    r.add_header('Content-Type', 'application/json')
    if user:
        r.add_header('Authorization', 'Basic ' + base64.b64encode(':'.join(user).encode()).decode())
    if token:
        r.add_header('Authorization', 'Bearer ' + token)
    try:
        with urllib.request.urlopen(r, timeout=60, context=ctx) as a:
            return a.status, json.loads(a.read() or b'null')
    except urllib.error.HTTPError as e:
        b = e.read()
        try:
            return e.code, json.loads(b)
        except ValueError:
            return e.code, b.decode(errors='replace')
    except (OSError, ValueError) as e:
        return 0, str(e)


def wait(what, f, seconds=300):
    end = time.time() + seconds
    while True:
        out = f()
        if out is not None:
            return out
        if time.time() > end:
            fail(what + ' does not answer')
        time.sleep(3)


def env(path):
    out = {}
    with open(path) as f:
        for line in f:
            m = re.match(r'''\s*([A-Z_]+)=(['"]?)(.*)\2\s*$''', line)
            if m:
                out[m[1]] = m[3]
    return out


def put(path, text, mode, like):
    st = os.stat(like)
    fd = os.open(path + '.new', os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, 'w') as f:
        f.write(text)
    os.chown(path + '.new', st.st_uid, st.st_gid)
    os.chmod(path + '.new', mode)
    os.rename(path + '.new', path)


class Plain(yaml.SafeDumper):
    """Without aliases for what occurs twice, which Wazuh does not understand."""

    def ignore_aliases(self, data):
        return True


want = json.load(sys.stdin)
ldap = want['ldap']
admin = (want['admin']['user'], want['admin']['password'])

# ---- the indexer, which has the accounts of the web page ----

INDEXER = 'https://127.0.0.1:9200'
plain = ssl.create_default_context(cafile=IDX + '/certs/root-ca.pem')
plain.check_hostname = False
power = ssl.create_default_context(cafile=IDX + '/certs/root-ca.pem')
power.check_hostname = False
power.load_cert_chain(IDX + '/certs/admin.pem', IDX + '/certs/admin-key.pem')
API = INDEXER + '/_plugins/_security/api/'

wait('the database of Wazuh', lambda: 1 if call(API + 'internalusers', ctx=power)[0] == 200 else None)

if call(INDEXER + '/_plugins/_security/authinfo', ctx=plain, user=admin)[0] != 200:
    p = subprocess.run(['bash', HOME + '/tools/wazuh-passwords-tool.sh', '-u', admin[0], '-p'], input=admin[1] + '\n', text=True, capture_output=True)
    wait('the new password of ' + admin[0], lambda: 1 if call(INDEXER + '/_plugins/_security/authinfo', ctx=plain, user=admin)[0] == 200 else None, 60) if p.returncode == 0 else fail('the password of %s could not be changed: %s' % (admin[0], (p.stderr or p.stdout).strip()[-300:]))

ca = SEC + '/orchestration-ldap-ca.pem'
with open(SEC + '/config.yml') as f:
    text = f.read()
conf = yaml.safe_load(text)
before = json.dumps(conf, sort_keys=True)
dyn = conf['config']['dynamic']
auth = dyn['authc'].setdefault('ldap', {})
authz = dyn.setdefault('authz', {}).setdefault('roles_from_myldap', {})
if ldap:
    with open('/usr/local/share/ca-certificates/orchestration.crt') as f:
        put(ca, f.read(), 0o640, SEC + '/config.yml')
    # Only members of these groups get in at all.
    allowed = ''.join('(memberOf=cn=%s,ou=groups,%s)' % (r['group'], ldap['base']) for r in ldap['rights']) or '(!(objectClass=*))'
    people = {
        'enable_ssl': True, 'enable_start_tls': False, 'enable_ssl_client_auth': False, 'verify_hostnames': True,
        'pemtrustedcas_filepath': ca, 'hosts': [ldap['host'] + ':636'], 'bind_dn': ldap['user'], 'password': ldap['password'],
        'userbase': 'ou=people,' + ldap['base'], 'usersearch': '(&(uid={0})(|%s))' % allowed, 'username_attribute': 'uid',
    }
    auth.update({
        'description': 'Accounts of the LDAP server', 'http_enabled': True, 'transport_enabled': False, 'order': 5,
        'http_authenticator': {'type': 'basic', 'challenge': False},
        'authentication_backend': {'type': 'ldap', 'config': people},
    })
    authz.update({
        'description': 'Groups of the LDAP server', 'http_enabled': True, 'transport_enabled': False,
        'authorization_backend': {'type': 'ldap', 'config': dict(
            people, rolebase='ou=groups,' + ldap['base'], rolesearch='(member={0})', userroleattribute=None, userrolename='disabled',
            rolename='cn', resolve_nested_roles=False, skip_users=['admin', 'kibanaserver', 'wazuh-manager'])},
    })
else:
    auth['http_enabled'] = authz['http_enabled'] = False
    for x in auth.get('authentication_backend', {}), authz.get('authorization_backend', {}):
        (x.get('config') or {}).update({'password': None, 'bind_dn': None})
if json.dumps(conf, sort_keys=True) != before:
    put(SEC + '/config.yml', '---\n# Changed by the orchestration server.\n' + yaml.dump(conf, Dumper=Plain, sort_keys=False), 0o640, SEC + '/config.yml')
# Loaded each time: a restored database may have another one.
for i in range(6):
    p = subprocess.run([HOME + '/plugins/wazuh-indexer-security/tools/securityadmin.sh', '-f', SEC + '/config.yml', '-t', 'config', '-icl', '-nhnv', '-h', '127.0.0.1', '-p', '9200',
                        '-cacert', IDX + '/certs/root-ca.pem', '-cert', IDX + '/certs/admin.pem', '-key', IDX + '/certs/admin-key.pem'],
                       env={'PATH': os.environ['PATH'], 'OPENSEARCH_CONF_DIR': IDX, 'OPENSEARCH_PATH_CONF': IDX, 'JAVA_HOME': HOME + '/jdk', 'OPENSEARCH_JAVA_HOME': HOME + '/jdk'}, cwd='/', text=True, capture_output=True)
    if p.returncode == 0:
        break
    time.sleep(5)
else:
    fail('the sign-in of Wazuh could not be set up: ' + (p.stdout + p.stderr).strip()[-300:])

rights = ldap['rights'] if ldap else []
admins = [r['group'] for r in rights if r['profile'] == 'Administrator']
readers = [r['group'] for r in rights if r['profile'] == 'Read only']


def security(method, path, body):
    code, a = call(API + path, method, body, ctx=power)
    if code not in (200, 201):
        fail('the rights in Wazuh could not be set: %s' % (a.get('message') if isinstance(a, dict) else a))


security('PUT', 'roles/' + ROLE, {
    'description': 'Made by the orchestration server: may look at everything of Wazuh',
    'cluster_permissions': ['cluster_composite_ops_ro', 'cluster_monitor'],
    'index_permissions': [{'index_patterns': ['wazuh-*', '.wazuh-*'], 'allowed_actions': ['read', 'indices_monitor', 'indices:admin/mappings/get', 'indices:admin/aliases/get', 'indices:admin/get', 'indices:admin/resolve/index']}],
})
# Mappings that somebody made in Wazuh stay. Ours are remembered in the description.
for role, groups in (('all_access', admins), (ROLE, readers), ('kibana_user', readers), ('security_analytics_read_access', readers), ('alerting_read_access', readers), ('notifications_read_access', readers)):
    code, a = call(API + 'rolesmapping/' + role, ctx=power)
    now = a.get(role, {}) if code == 200 and isinstance(a, dict) else {}
    m = re.search(r'\[groups from the orchestration server: ([^\]]*)\]', now.get('description') or '')
    ours = set(m[1].split()) if m else set()
    text = re.sub(r'\s*\[groups from the orchestration server: [^\]]*\]', '', now.get('description') or '')
    keep = [g for g in now.get('backend_roles', []) if g not in ours]
    security('PUT', 'rolesmapping/' + role, {
        'backend_roles': sorted(set(keep) | set(groups)), 'hosts': now.get('hosts', []), 'users': now.get('users', []), 'and_backend_roles': now.get('and_backend_roles', []),
        'description': (text + (' [groups from the orchestration server: %s]' % ' '.join(groups) if groups else '')).strip()})
call(API + 'cache', 'DELETE', ctx=power)

# ---- the manager, which has rights of its own ----

MANAGER = 'https://127.0.0.1:55000'
inside = ssl.create_default_context(cafile='/etc/wazuh-manager/export/ca.pem')
inside.check_hostname = False
secrets = env('/etc/wazuh-manager/export/credentials.env')


def sign_in():
    code, a = call(MANAGER + '/security/user/authenticate', 'POST', ctx=inside, user=('wazuh', secrets.get('WAZUH_MANAGER_API_PASSWORD', '')))
    return a['data']['token'] if code == 200 else None


token = wait('the manager of Wazuh', sign_in)


def manager(method, path, body=None):
    global token
    for _ in range(20):
        code, a = call(MANAGER + path, method, body, ctx=inside, token=token)
        if code not in (0, 401, 503):
            break
        time.sleep(3)  # it was started a moment ago, and forgets who signed in before
        token = wait('the manager of Wazuh', sign_in)
    if code != 200 or a.get('error', 0) not in (0, 2):
        fail('the rights in Wazuh could not be set: %s' % (a.get('detail') or a.get('message') if isinstance(a, dict) else a))
    return a.get('data', {})


roles = {r['name']: r['id'] for r in manager('GET', '/security/roles?limit=500')['affected_items']}
old = {r['name']: r['id'] for r in manager('GET', '/security/rules?limit=500')['affected_items'] if r['name'].startswith(RULE)}
if old:
    manager('DELETE', '/security/rules?rule_ids=' + ','.join(str(i) for i in old.values()))
for name, role, groups in (('administrators', 'administrator', admins), ('readers', 'readonly', readers)):
    for i, g in enumerate(groups):
        rule = manager('POST', '/security/rules', {'name': '%s%s-%d' % (RULE, name, i), 'rule': {'FIND': {'backend_roles': "r'^%s$'" % re.escape(g)}}})
        manager('POST', '/security/roles/%s/rules?rule_ids=%s' % (roles[role], rule['affected_items'][0]['id']))
print('Wazuh is set up')
