// What Linux finds in a machine, the same for clients and for the server itself.
import { h, bytes, panel, list, table } from './ui.js';

export const driveType = d => d.borrowed ? 'USB drive of another machine' : d.transport === 'usb' ? 'USB drive' : `${(d.transport || '').toUpperCase()} ${d.rotational ? 'hard disk' : 'solid state'}`.trim();
export const partitionText = d => d.partitions.map(p => `${p.name}${p.fsType ? ' ' + p.fsType : ''}${p.label ? ` "${p.label}"` : ''}`).join(', ') || 'None';

export const machinePanel = (i, extra = []) => panel('Machine', h('div', { class: 'in' }, list([['Model', `${i.vendor} ${i.product}`.trim() || 'Unknown'], ['Mainboard', i.board || 'Unknown'], ['Serial number', i.serial || 'None'], ...extra, ['Firmware', [i.firmware.toUpperCase(), i.bios].filter(Boolean).join(', ')]])));

export const processorPanel = (i, extra = []) => panel('Processor and memory', h('div', { class: 'in' }, list([['Processor', i.cpu], ['Layout', `${i.sockets} socket${i.sockets > 1 ? 's' : ''}, ${i.cores} cores, ${i.threads} threads`], ...extra,
  ['Memory', bytes(i.memoryBytes)], ['Graphics', i.gpus.length ? i.gpus.map(g => h('div', {}, g)) : 'None found']])));

// devicePanels lists the memory modules and everything on the USB and PCI buses.
// usb, when given, takes the place of the plain list of USB devices.
export function devicePanels(i, usb) {
  const mods = i.modules || [], devs = i.devices || [];
  const devTable = (bus, title, empty) => panel(title, table(['Kind', 'Name', 'Driver', 'Position'], devs.filter(d => d.bus === bus).map(d => h('tr', {},
    h('td', {}, d.class || 'Other'), h('td', {}, d.name || 'Unknown'), h('td', {}, d.driver || h('span', { class: 'muted' }, 'None')), h('td', { class: 'mono' }, d.id))), empty));
  return [
    mods.length ? panel('Memory modules', table(['Slot', '#Size', 'Type', '#Speed', 'Maker', 'Part number'], mods.map(m => h('tr', {}, h('td', {}, m.slot), m.sizeBytes ? [h('td', { class: 'num' }, bytes(m.sizeBytes, 0)), h('td', {}, m.type), h('td', { class: 'num' }, m.speedMt ? `${m.speedMt} MT/s` : ''), h('td', {}, m.maker), h('td', { class: 'mono' }, m.part)] : h('td', { colspan: 5, class: 'muted' }, 'Empty'))), '')) : null,
    usb || devTable('usb', 'USB devices', 'No USB devices found.'),
    devTable('pci', 'PCI devices', 'No PCI devices found.'),
    devs.some(d => d.bus === 'other') ? devTable('other', 'Other', '') : null];
}
