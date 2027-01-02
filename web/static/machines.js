// The machines that run VMs: the clients, and the server itself with the number -1. See internal/server/hostvms.go.
export const isHost = c => c?.id === -1;
export const machineOf = (s, id) => id === -1 ? s.host.own : s.clients.find(c => c.id === id);
export const machinesOf = s => [s.host.own, ...s.clients];
// What a machine is called in a text.
export const kindOf = c => isHost(c) ? 'server' : 'client';
export const pcOf = c => isHost(c) ? 'server' : 'PC';
export const nameIn = c => isHost(c) ? 'this server' : c.name;
// machineLink is the address of a machine itself, and newVMLink that of its page for a new VM.
export const machineLink = c => isHost(c) ? '#server' : `#client/${c.id}`;
export const newVMLink = c => isHost(c) ? 'server/own-vms/new' : `client/${c.id}/new-vm`;
// hostAddress leads from a page of a client to the same one of the server.
export const hostAddress = page => 'server/' + ({ hypervisor: 'own-vms', 'new-vm': 'own-vms/new', hardware: 'hardware' }[page.split('/')[0]] || 'summary');
// nicsFor lists the network adapters for VMs. One that the server uses for its second network is left out.
export const nicsFor = (s, c) => c.inventory.nics.filter(x => !isHost(c) || x.mac !== s.settings.uplink.interface)
  .map(x => [x.mac, x.boot || x.mac === c.bootMac ? `${x.name}: shared with the ${isHost(c) ? 'server' : 'hypervisor'} (client network)` : `${x.name}: ${x.model || x.mac}`]);
