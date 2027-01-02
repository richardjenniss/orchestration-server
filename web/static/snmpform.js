// The fields for reaching a device over SNMP, for a UPS or for measured values.
import { h, field, text, number, select } from './ui.js';

const secret = saved => h('input', { type: 'password', autocomplete: 'new-password', placeholder: saved ? 'Saved. Leave empty to keep it' : '' });

// x is what is saved, without the secrets. has says which of them exist. ups is for the
// network card of a UPS, which often doesn't know v2c.
export function snmpFields(x, has = {}, ups = false) {
  const isNew = !x;
  x = x || { address: '', port: 161, version: ups ? '3' : '2c' };
  const address = text(x.address, { placeholder: '10.77.0.20' }), port = number(x.port || 161, { min: 1, max: 65535 }), version = select(x.version, ups ? [['3', 'SNMP v3 (encrypted)'], ['1', 'SNMP v1'], ['2c', 'SNMP v2c']] : [['2c', 'SNMP v2c'], ['3', 'SNMP v3'], ['1', 'SNMP v1 (old devices)']]);
  const community = secret(has.hasCommunity), user = text(x.user), authKey = secret(has.hasAuthKey), privKey = secret(has.hasPrivKey);
  const auth = select(x.authProto || (isNew ? 'SHA' : ''), [['', 'None'], ...['SHA', 'SHA-256', 'SHA-512', 'MD5'].map(p => [p, p])]), priv = select(x.privProto || (isNew ? 'AES-128' : ''), [['', 'None'], ...['AES-128', 'AES-256', 'AES-256 (Blumenthal)', 'DES'].map(p => [p, p])]);
  const r = { community: field('Community', community, 'Read access is enough to read values. Many devices use "public".'), user: field('User', user), auth: field('Authentication', auth), authKey: field('Authentication password', authKey), priv: field('Encryption', priv), privKey: field('Encryption password', privKey) };
  const show = (n, on) => { n.style.display = on ? '' : 'none'; };
  const sync = () => {
    const v3 = version.value === '3';
    show(r.community, !v3); show(r.user, v3); show(r.auth, v3); show(r.authKey, v3 && auth.value); show(r.priv, v3 && auth.value); show(r.privKey, v3 && auth.value && priv.value);
  };
  for (const s of [version, auth, priv]) s.addEventListener('change', sync);
  sync();
  return {
    el: h('div', {}, field('Address', address, 'This server must be able to reach it.'), field('Port', port), field('Version', version, ups ? 'Turn it on in the card first. CyberPower\'s RMCARD205 has v3 and v1, not v2c, and wants passwords of 16 to 31 characters for v3. Its AES is the AES-128 here.' : undefined), Object.values(r)),
    get value() {
      const v = { address: address.value.trim(), port: Number(port.value), version: version.value };
      return version.value === '3' ? { ...v, user: user.value.trim(), authProto: auth.value, authKey: authKey.value, privProto: auth.value && priv.value, privKey: privKey.value } : { ...v, community: community.value };
    },
  };
}
