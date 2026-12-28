/**
 * The device list, shared by the Devices page and the badge on its nav link.
 * Loaded for administrators only, and again on every `devices_changed`.
 */
import { computed, ref } from 'vue';
import { on } from './sharedWS.js';
import { errorText, listDevices } from './devices.js';

export const devices = ref([]);
export const sharedSecret = ref(null);
export const loaded = ref(false);
export const loading = ref(false);
export const loadError = ref('');
export const pendingCount = computed(() => devices.value.filter((d) => d.state === 'pending').length);

let stop = [];
// Only the answer to the newest request counts: an older one may arrive later.
let latest = 0;

export async function loadDevices() {
  const mine = ++latest;
  loading.value = true;
  try {
    const answer = await listDevices();
    if (mine !== latest) return;
    devices.value = answer.devices;
    sharedSecret.value = answer.sharedSecret;
    loaded.value = true;
    loadError.value = '';
  } catch (err) {
    if (mine !== latest) return;
    loadError.value = errorText(err);
  }
  loading.value = false;
}

export function watchDevices() {
  if (stop.length) return;
  // `open` too: changes made while the socket was down were never announced.
  stop = [on('devices_changed', loadDevices), on('open', loadDevices)];
  loadDevices();
}

export function forgetDevices() {
  stop.forEach((off) => off());
  stop = [];
  latest++;
  devices.value = [];
  sharedSecret.value = null;
  loaded.value = false;
  loading.value = false;
  loadError.value = '';
}
