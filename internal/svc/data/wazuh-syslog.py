# Teaches Wazuh to read the messages of UniFi and MikroTik in the CEF format, which
# its own decoders don't know. Makes them in Wazuh's space for drafts, as somebody
# would do on its page, and puts them into use. Only what has our name is touched.
# Runs in the container of Wazuh, and may run again at any time.
import json
import ssl
import sys
import time
import urllib.error
import urllib.request

IDX = '/etc/wazuh-indexer/certs/'
API = 'https://127.0.0.1:9200/_plugins/_content_manager/'
TITLE, ROOT = 'orchestration-syslog', 'orchestration-root'
META = {'title': '', 'author': 'Orchestration Server', 'description': '', 'documentation': '', 'references': ['https://github.com/richardjenniss/orchestration-server']}

ctx = ssl.create_default_context(cafile=IDX + 'root-ca.pem')
ctx.check_hostname = False
ctx.load_cert_chain(IDX + 'admin.pem', IDX + 'admin-key.pem')


def fail(why):
    print('FAILED ' + why)
    sys.exit(1)


def send(url, method='GET', body=None):
    """Returns the status and the answer. A status of 0 means no answer."""
    r = urllib.request.Request(url, method=method, data=None if body is None else json.dumps(body).encode())
    r.add_header('Content-Type', 'application/json')
    try:
        with urllib.request.urlopen(r, timeout=120, context=ctx) as a:
            return a.status, json.loads(a.read() or b'null')
    except urllib.error.HTTPError as e:
        b = e.read()
        try:
            return e.code, json.loads(b)
        except ValueError:
            return e.code, b.decode(errors='replace')
    except (OSError, ValueError) as e:
        return 0, str(e)


def call(path, method='GET', body=None):
    for i in range(40):
        code, a = send(API + path, method, body)
        if code not in (0, 429, 503):
            break
        time.sleep(3)  # Wazuh was started a moment ago
    if code not in (200, 201):
        fail('Wazuh refused the decoder for CEF: %s' % (a.get('message') or a.get('error') if isinstance(a, dict) else a))
    return a


def find(index, query):
    """Searches Wazuh's own store of decoders, which its interface can't list."""
    code, a = send('https://127.0.0.1:9200/%s/_search' % index, 'POST', {'size': 100, 'query': {'bool': {'filter': query}}})
    if code == 404:
        return []
    if code != 200:
        fail('the decoders in Wazuh can not be read: %s' % a)
    return [h['_source']['document'] for h in a['hits']['hits']]


# ---- the decoders ----

def regex(field, pattern):
    return "regex_extract($%s, '%s')" % (field, pattern.replace('\\', '\\\\'))


def value(key):
    """The value of a key. Values may have spaces, so it ends where the next key starts."""
    return regex('_ext', r'(?:^|\s)%s=(.*?)\s*(?:\s[A-Za-z][A-Za-z0-9_.]*=|$)' % key)


def word(key):
    return regex('_ext', r'(?:^|\s)%s=(\S+)' % key)


def text(pattern):
    return regex('message', pattern)


def put(*pairs):
    return {'map': [{k: v} for k, v in pairs]}


def when(check, *pairs):
    return {'check': check, **put(*pairs)}


def kind(check, category, *types, **more):
    return when(check, *[('event.category', 'array_append_unique(%s)' % category)] + [('event.type', 'array_append_unique(%s)' % t) for t in types] + [(k.replace('_', '.'), v) for k, v in more.items()])


COMMON = [
    put(('event.kind', 'event'), ('event.dataset', 'cef'), ('message', value('msg'))),
    # A name as the severity, as MikroTik has it.
    when("string_eq($_sev, 'Low')", ('event.severity', 3)),
    when("string_eq($_sev, 'Medium')", ('event.severity', 6)),
    when("string_eq($_sev, 'High')", ('event.severity', 8)),
    when("string_eq($_sev, 'Very-High')", ('event.severity', 10)),
    when("regex_match($_sev, '^[0-9]+$')", ('event.severity', 'parse_long($_sev)')),
]
# The names of actions are those that the rules of Wazuh look for, so its rules for
# sign-ins, settings and attacks work for these devices too.
# Fields that the format names itself. They come after what was read from the text.
FIELDS = put(
    ('_src', word('src')), ('source.ip', '$_src'), ('_spt', word('spt')), ('source.port', 'parse_long($_spt)'), ('source.mac', word('smac')),
    ('_dst', word('dst')), ('destination.ip', '$_dst'), ('_dpt', word('dpt')), ('destination.port', 'parse_long($_dpt)'), ('destination.mac', word('dmac')),
    ('_proto', word('proto')), ('network.transport', 'lowercase($_proto)'), ('network.application', word('app')),
    ('observer.ingress.interface.name', value('deviceInboundInterface')), ('observer.egress.interface.name', value('deviceOutboundInterface')),
    ('event.outcome', word('outcome')), ('event.reason', value('reason')), ('_act', value('act')), ('_act', 'lowercase($_act)'))
RELATED = [
    when([{'source.ip': 'exists()'}], ('related.ip', 'array_append_unique($source.ip)')),
    when([{'destination.ip': 'exists()'}], ('related.ip', 'array_append_unique($destination.ip)')),
    when([{'user.name': 'exists()'}], ('related.user', 'array_append_unique($user.name)')),
    when([{'observer.hostname': 'exists()'}], ('related.hosts', 'array_append_unique($observer.hostname)')),
    when([{'event.category': 'not_exists()'}], ('event.category', 'array_append(network)')),
    when([{'event.type': 'not_exists()'}], ('event.type', 'array_append(info)')),
]
# RouterOS's words, and what Wazuh calls it.
CHANGES = ('added', 'created'), ('changed', 'modified'), ('removed', 'deleted')
FIREWALL = ('added', 'added'), ('changed', 'modified'), ('removed', 'deleted')
# Our syslog server writes the time, the device, and the message as it came.
START = '<event.start/2018-08-14T14:30:02.203151+00:00> <observer.hostname> CEF:<_v/long>|'

DECODERS = [
    {
        'name': 'decoder/orchestration-cef/0', 'about': 'Messages in the CEF format from the syslog server',
        'check': "contains($event.original, ' CEF:')",
        'normalize': [put(('_orchestration', 'cef'))],
    },
    {
        'name': 'decoder/orchestration-cef-unifi/0', 'about': 'UniFi: the Network application and UniFi OS, in the CEF format',
        'parents': ['decoder/orchestration-cef/0'],
        'check': "contains($event.original, '|Ubiquiti|')",
        # UniFi OS leaves out one field of the header.
        'parse|event.original': [
            START + '<observer.vendor>|<observer.product>|<observer.version>|<event.code>|<event.action>|<_sev/long>|<_ext>',
            START + '<observer.vendor>|<observer.product>|<observer.version>|<event.action>|<_sev/long>|<_ext>',
        ],
        'normalize': COMMON[:1] + [
            put(('event.severity', '$_sev'), ('observer.type', 'network'),
                ('_cat', value('UNIFIcategory')), ('_sub', value('UNIFIsubCategory')), ('rule.category', '$_sub'), ('rule.ruleset', value('UNIFIpolicyName')), ('rule.name', '$event.action'),
                ('observer.name', value('UNIFIdeviceName')), ('observer.mac', word('UNIFIdeviceMac')), ('network.name', value('UNIFIwifiName')),
                ('source.ip', word('UNIFIclientIp')), ('source.mac', word('UNIFIclientMac')), ('source.domain', value('UNIFIclientHostname')),
                ('user.name', text(r'^(\S+) accessed ')), ('user.name', value('UNIFIadmin')), ('user.name', value('suser'))),
            FIELDS,
            kind("contains($_sub, 'Intrusion') OR contains($event.action, 'Threat') OR contains($event.action, 'Honeypot')", 'intrusion_detection', 'info', event_kind='alert', event_action='alert-triggered'),
            kind("contains($rule.name, 'Blocked') OR contains($message, ' blocked')", 'network', 'denied'),
            kind("contains($rule.name, 'Admin Accessed') OR contains($message, ' accessed ')", 'authentication', 'start', event_action='logged-in', event_outcome='success'),
            kind("contains($rule.name, 'Config') OR contains($rule.name, 'Changed')", 'configuration', 'change', event_action='config-modified'),
            kind("contains($rule.name, 'Client Connected')", 'session', 'start'),
            kind("contains($rule.name, 'Client Disconnected')", 'session', 'end'),
        ] + RELATED,
    },
    {
        'name': 'decoder/orchestration-cef-mikrotik/0', 'about': 'MikroTik: RouterOS in the CEF format',
        'parents': ['decoder/orchestration-cef/0'],
        'check': "contains($event.original, '|MikroTik|')",
        'parse|event.original': [START + '<observer.vendor>|<observer.product>|<observer.version>|<event.code>|<log.logger>|<_sev>|<_ext>'],
        'normalize': COMMON + [
            put(('observer.type', 'router'), ('observer.name', value('dvchost')), ('_dvc', word('dvc')), ('observer.ip', 'array_append($_dvc)')),
            when("contains($log.logger, 'info')", ('log.level', 'info')),
            when("contains($log.logger, 'warning')", ('log.level', 'warning')),
            when("contains($log.logger, 'error')", ('log.level', 'error')),
            when("contains($log.logger, 'critical')", ('log.level', 'critical')),
            # A rule of the firewall: "drop input: in:ether1 out:(unknown 0), proto TCP (SYN), 1.2.3.4:5->6.7.8.9:22, len 60"
            when("contains($log.logger, 'firewall')",
                 ('event.category', 'array_append_unique(network)'), ('event.type', 'array_append_unique(connection)'), ('event.action', 'firewall'),
                 ('observer.ingress.interface.name', text(r'\sin:([^\s(,]+)')), ('observer.egress.interface.name', text(r'\sout:([^\s(,]+)')),
                 ('source.mac', text(r'src-mac ([0-9A-Fa-f:]{17})')), ('_proto', text(r'proto ([A-Za-z0-9-]+)')), ('network.transport', 'lowercase($_proto)'),
                 ('source.ip', text(r', ([0-9]+[.][0-9.]+)(?::[0-9]+)?->')), ('_spt', text(r', [0-9.]+:([0-9]+)->')), ('source.port', 'parse_long($_spt)'),
                 ('destination.ip', text(r'->([0-9]+[.][0-9.]+)')), ('_dpt', text(r'->[0-9.]+:([0-9]+)')), ('destination.port', 'parse_long($_dpt)'),
                 ('rule.name', text(r'^(.*?)\s*(?:input|forward|output|prerouting|postrouting|srcnat|dstnat): '))),
            when("contains($log.logger, 'account') OR contains($message, 'login failure') OR contains($message, 'logged in') OR contains($message, 'logged out')",
                 ('event.category', 'array_append_unique(authentication)'),
                 ('user.name', text(r'user (.+?) (?:from|logged|via) ')), ('source.ip', text(r' from ([0-9A-Fa-f.:]+) via'))),
            when("contains($message, 'login failure')", ('event.action', 'authentication-failure'), ('event.type', 'array_append_unique(start)'), ('event.outcome', 'failure')),
            when("contains($message, 'logged in')", ('event.action', 'logged-in'), ('event.type', 'array_append_unique(start)'), ('event.outcome', 'success')),
            when("contains($message, 'logged out')", ('event.action', 'logged-out'), ('event.type', 'array_append_unique(end)'), ('event.outcome', 'success')),
            # "filter rule changed by winbox:admin@192.168.88.5"
            *[kind("contains($message, ' %s by ')" % word, 'configuration', 'change', event_action='config-' + action) for word, action in CHANGES],
            *[when("regex_match($message, '^(filter|nat|raw|mangle) rule %s by ')" % word, ('event.action', 'firewall-rule-' + action)) for word, action in FIREWALL],
            when("string_eq($event.type.0, 'change')", ('user.name', text(r' by [a-z-]+:([^@\s]+)@')), ('source.ip', text(r' by [a-z-]+:[^@\s]+@([0-9A-Fa-f.:]+)'))),
            FIELDS,
            put(('user.name', value('suser')), ('user.name', value('duser'))),
            when("regex_match($_act, '^(drop|reject|deny|block)') OR regex_match($message, '^(?i:drop|reject|deny|block)')", ('event.type', 'array_append_unique(denied)')),
        ] + RELATED,
    },
    {
        'name': 'decoder/orchestration-cef-other/0', 'about': 'Other devices that send CEF',
        'parents': ['decoder/orchestration-cef/0'],
        # Wazuh has decoders of its own for the last two.
        'check': ' AND '.join("NOT contains($event.original, '|%s|')" % v for v in ('Ubiquiti', 'MikroTik', 'Cisco', 'Citrix')),
        'parse|event.original': [START + '<observer.vendor>|<observer.product>|<observer.version>|<event.code>|<event.action>|<_sev>|<_ext>'],
        'normalize': COMMON + [
            put(('observer.name', value('dvchost')), ('_dvc', word('dvc')), ('observer.ip', 'array_append($_dvc)')),
            FIELDS,
            put(('user.name', value('suser')), ('user.name', value('duser'))),
            when("regex_match($_act, '^(drop|reject|deny|block)')", ('event.type', 'array_append_unique(denied)')),
        ] + RELATED,
    },
]


def resource(d):
    out = {k: v for k, v in d.items() if k != 'about'}
    return dict(out, enabled=True, metadata=dict(META, title=d['name'].split('/')[1], description=d['about']))


def same(a, b):
    """Whether Wazuh has all of what we want. It adds dates and the like."""
    if isinstance(a, dict):
        return isinstance(b, dict) and all(same(v, b.get(k)) for k, v in a.items())
    if isinstance(a, list):
        return isinstance(b, list) and len(a) == len(b) and all(same(x, y) for x, y in zip(a, b))
    return a == b


# ---- into Wazuh ----

DRAFT = {'term': {'space.name': 'draft'}}
STORE = 'wazuh-threatintel-'
policy = find(STORE + 'policies', [DRAFT])
if not policy:
    fail('Wazuh has no space for own decoders')
policy = policy[0]
drafts = {d['name']: d for d in find(STORE + 'decoders', [DRAFT])}
groups = {i['metadata']['title']: i for i in find(STORE + 'integrations', [DRAFT])}


def integration(title, about, category):
    if title in groups:
        return groups[title]['id']
    return call('integrations', 'POST', {'resource': {'metadata': dict(META, title=title, description=about), 'category': category, 'enabled': True}})['message']


# Everything that Wazuh reads starts at one decoder. Somebody may have set one already.
root = policy.get('root_decoder')
parent = next((n for n, d in drafts.items() if d['id'] == root), None)
if parent in (None, 'decoder/orchestration-root/0'):
    parent = 'decoder/orchestration-root/0'
    # Of a kind that Wazuh doesn't keep: what only this decoder knows, the other space has.
    DECODERS.insert(0, {'name': parent, 'about': 'The start of the decoders in this space. Own ones may have it as their parent.', 'normalize': [put(('event.kind', 'event'))]})
next(d for d in DECODERS if d['name'] == 'decoder/orchestration-cef/0')['parents'] = [parent]

gid = {TITLE: integration(TITLE, 'UniFi and MikroTik in the CEF format. Made by the orchestration server, which also changes it.', 'network-activity')}
if parent == 'decoder/orchestration-root/0':
    gid[ROOT] = integration(ROOT, 'The start of the decoders in this space. Made by the orchestration server.', 'unclassified')
ids = {}
for d in DECODERS:
    want, has = resource(d), drafts.get(d['name'])
    if has is None:
        ids[d['name']] = call('decoders', 'POST', {'integration': gid[ROOT if d['name'] == 'decoder/orchestration-root/0' else TITLE], 'resource': want})['message']
    else:
        ids[d['name']] = has['id']
        if not same(want, has) or ('parents' in has) != ('parents' in want):
            call('decoders/' + has['id'], 'PUT', {'resource': want})
policy = find(STORE + 'policies', [DRAFT])[0]
if parent == 'decoder/orchestration-root/0' and policy.get('root_decoder') != ids[parent]:
    new = {k: policy.get(k) for k in ('metadata', 'integrations', 'filters', 'enrichments', 'enabled', 'index_unclassified_events', 'index_discarded_events')}
    call('policy/draft', 'PUT', {'resource': dict(new, root_decoder=ids[parent])})
    policy['root_decoder'] = ids[parent]

# Into use, by way of the space for tests. Drafts of somebody else stay drafts.
ours = set(ids.values()) | set(gid.values()) | {policy['id']}
# Somebody may have deleted ours in the drafts, and they were made again a moment ago.
ours |= {d['id'] for d in find(STORE + 'decoders', [{'terms': {'space.name': ['test', 'custom']}}]) if d['name'].startswith('decoder/orchestration-')}
ours |= {i['id'] for i in find(STORE + 'integrations', [{'terms': {'space.name': ['test', 'custom']}}]) if i['metadata']['title'] in (TITLE, ROOT)}
moved = 0
for space, to in ('draft', 'test'), ('test', 'custom'):
    changes = call('promote?space=' + space)['changes']
    changes = {k: [c for c in v if c['id'] in ours] for k, v in changes.items()}
    # The list of integrations would be different only for a draft of somebody else.
    if not any(v for k, v in changes.items() if k != 'policy') and find(STORE + 'policies', [{'term': {'space.name': to}}])[0].get('root_decoder') == policy['root_decoder']:
        continue
    theirs = [i['metadata']['title'] for i in find(STORE + 'integrations', [{'term': {'space.name': space}}]) if i['id'] not in ours and i['id'] in {c['id'] for c in call('promote?space=' + space)['changes']['integrations'] if c['operation'] == 'add'}]
    if theirs:
        # Wazuh then refuses to take over anything else.
        fail('Wazuh holds a draft of somebody, %s. As long as it is not promoted or deleted in Wazuh, under Ruleset management, Wazuh takes no other decoders into use.' % ', '.join(theirs))
    call('promote', 'POST', {'space': space, 'changes': changes})
    moved = 1
print('CEF from UniFi and MikroTik is ' + ('set up' if moved else 'as it was'))
