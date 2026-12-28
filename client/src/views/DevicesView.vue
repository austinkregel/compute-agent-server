<template>
  <div class="max-w-7xl mx-auto px-4 sm:px-6 lg:px-8 py-6 space-y-6">
    <div>
      <h1 class="text-lg font-semibold text-gray-900 dark:text-gray-100">Devices</h1>
      <p class="text-sm text-gray-500 dark:text-gray-400 mt-1">
        Machines that identify themselves with a key of their own. A new one gets no commands until you approve it.
      </p>
    </div>

    <div v-if="loadError" role="alert" class="p-3 rounded-md text-sm bg-red-50 text-red-700 dark:bg-red-900/30 dark:text-red-300 flex flex-wrap items-center gap-3">
      <span>The list could not be loaded. {{ loadError }}<template v-if="loaded"> What is shown below may be out of date.</template></span>
      <button type="button" class="underline" :disabled="loading" @click="loadDevices">Try again</button>
    </div>

    <div role="status" aria-live="polite">
      <p v-if="message" class="p-3 rounded-md text-sm bg-green-50 text-green-700 dark:bg-green-900/30 dark:text-green-300">{{ message }}</p>
    </div>

    <div v-if="failures.length" role="alert" class="p-3 rounded-md text-sm bg-red-50 text-red-700 dark:bg-red-900/30 dark:text-red-300">
      <p class="font-medium">Not done:</p>
      <ul class="list-disc pl-5">
        <li v-for="f in failures" :key="f.clientId"><span class="font-semibold break-all">{{ f.clientId }}</span>: {{ f.message }}</li>
      </ul>
      <button type="button" class="underline mt-1" @click="failures = []">Dismiss</button>
    </div>

    <p v-if="!loaded && loading" class="text-sm text-gray-500 dark:text-gray-400">Loading…</p>

    <template v-if="loaded">
      <section
        aria-labelledby="pending"
        class="rounded-lg bg-white dark:bg-gray-800 border overflow-hidden"
        :class="pendingCount ? 'border-amber-400 dark:border-amber-600' : 'border-gray-200 dark:border-gray-700'"
      >
        <div class="px-4 py-3 border-b border-gray-200 dark:border-gray-700">
          <h2 id="pending" class="text-sm font-semibold text-gray-900 dark:text-gray-100">
            Waiting for approval <span class="text-gray-500 dark:text-gray-400 font-normal">({{ pendingCount }})</span>
          </h2>
          <p v-if="pendingCount" class="text-xs text-gray-500 dark:text-gray-400 mt-1">
            Approve a machine only if its check number is the same as the one the machine itself shows.
          </p>
        </div>

        <p v-if="!pendingCount" class="px-4 py-6 text-sm text-gray-500 dark:text-gray-400">No machine is waiting.</p>

        <ul v-if="groups.newMachines.length" class="divide-y divide-gray-200 dark:divide-gray-700">
          <PendingDevice
            v-for="d in groups.newMachines"
            :key="d.clientId"
            v-bind="rowProps(d)"
            @update:scope="chosen[d.clientId] = $event"
            @approve="approve(d)"
            @remove="remove(d)"
          />
        </ul>

        <template v-if="groups.migrated.length">
          <div class="px-4 py-2 flex flex-wrap items-center gap-3 bg-gray-50 dark:bg-gray-900/50 border-y border-gray-200 dark:border-gray-700">
            <label class="flex items-center gap-3 text-xs font-medium text-gray-700 dark:text-gray-300">
              <input
                type="checkbox"
                class="h-4 w-4 accent-indigo-600"
                :checked="allSelected"
                :indeterminate="selectedCount > 0 && !allSelected"
                :disabled="batchBusy"
                @change="selection = allSelected ? {} : selectAll(groups.migrated)"
              />
              Select all existing machines ({{ groups.migrated.length }})
            </label>
            <button
              type="button"
              :disabled="!selectedCount || batchBusy"
              class="ml-auto px-3 py-1.5 text-xs rounded-md bg-green-600 hover:bg-green-700 text-white disabled:opacity-50 transition-colors"
              @click="approveSelected"
            >{{ batchBusy ? 'Approving…' : `Approve selected (${selectedCount})` }}</button>
          </div>
          <ul class="divide-y divide-gray-200 dark:divide-gray-700">
            <PendingDevice
              v-for="d in groups.migrated"
              :key="d.clientId"
              v-bind="rowProps(d)"
              selectable
              :selected="!!selection[d.clientId]"
              @toggle="selection = toggleSelected(selection, d)"
              @update:scope="chosen[d.clientId] = $event"
              @approve="approve(d)"
              @remove="remove(d)"
            />
          </ul>
        </template>
      </section>
    </template>

    <AddMachine />

    <template v-if="loaded">
      <section aria-labelledby="machines" class="rounded-lg bg-white dark:bg-gray-800 border border-gray-200 dark:border-gray-700 overflow-hidden">
        <h2 id="machines" class="px-4 py-3 border-b border-gray-200 dark:border-gray-700 text-sm font-semibold text-gray-900 dark:text-gray-100">
          Approved and revoked <span class="text-gray-500 dark:text-gray-400 font-normal">({{ groups.others.length }})</span>
        </h2>
        <p v-if="!groups.others.length" class="px-4 py-6 text-sm text-gray-500 dark:text-gray-400">No machine has been approved yet.</p>
        <ul v-else class="divide-y divide-gray-200 dark:divide-gray-700">
          <li v-for="d in groups.others" :key="d.clientId" class="p-4 flex flex-wrap items-center gap-x-6 gap-y-3">
            <div class="min-w-0 flex-1 basis-64 space-y-1">
              <div class="flex flex-wrap items-center gap-2">
                <h3 class="text-sm font-semibold text-gray-900 dark:text-gray-100 break-all">{{ d.clientId }}</h3>
                <span
                  class="inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-medium"
                  :class="d.state === 'approved'
                    ? 'bg-green-100 text-green-800 dark:bg-green-900/40 dark:text-green-300'
                    : 'bg-red-100 text-red-800 dark:bg-red-900/40 dark:text-red-300'"
                >{{ d.state === 'approved' ? '✓ Approved' : '✕ Revoked' }}</span>
                <span class="text-xs text-gray-600 dark:text-gray-300">{{ scopeLabel(d.scope) }}</span>
              </div>
              <p class="text-xs text-gray-500 dark:text-gray-400">
                {{ sourceText(d) }} · {{ presence(d) }} · check number <span class="font-mono">{{ d.checkNumber }}</span>
              </p>
              <p v-if="d.approvedAt" class="text-xs text-gray-500 dark:text-gray-400">
                Approved {{ new Date(d.approvedAt).toLocaleString() }}<template v-if="d.approvedBy"> by {{ d.approvedBy }}</template>
              </p>
              <p v-if="keysChanged.has(d.clientId)" class="text-xs font-medium text-red-700 dark:text-red-300">
                <span aria-hidden="true">⚠</span> This machine's key changed while you were on this page. Its check number is now the one above.
              </p>
              <SharedSecretWarning v-if="d.sharedSecretPresent" />
            </div>

            <div class="flex flex-wrap items-center gap-2">
              <select
                :value="scopeFor(d)"
                :disabled="busy.has(d.clientId)"
                :aria-label="`Access for ${d.clientId}`"
                class="w-44 text-xs rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 text-gray-900 dark:text-gray-100 px-2 py-1.5"
                @change="chosen[d.clientId] = $event.target.value"
              >
                <option v-for="s in SCOPES" :key="s.value" :value="s.value" :disabled="!allowedScopes(d).includes(s.value)">
                  {{ s.label }}{{ allowedScopes(d).includes(s.value) ? '' : ' (not allowed)' }}
                </option>
              </select>
              <template v-if="d.state === 'approved'">
                <button
                  type="button"
                  :disabled="busy.has(d.clientId) || scopeFor(d) === d.scope"
                  :aria-label="`Change access of ${d.clientId}`"
                  class="px-3 py-1.5 text-xs rounded-md bg-indigo-600 hover:bg-indigo-700 text-white disabled:opacity-50 transition-colors"
                  @click="changeScope(d)"
                >Change access</button>
                <button
                  type="button"
                  :disabled="busy.has(d.clientId)"
                  :aria-label="`Revoke ${d.clientId}`"
                  class="px-2.5 py-1.5 text-xs rounded-md text-red-600 hover:bg-red-50 dark:text-red-400 dark:hover:bg-red-900/30 disabled:opacity-50 transition-colors"
                  @click="revoke(d)"
                >Revoke</button>
              </template>
              <button
                v-else
                type="button"
                :disabled="busy.has(d.clientId)"
                :aria-label="`Approve ${d.clientId} again`"
                class="px-3 py-1.5 text-xs rounded-md bg-green-600 hover:bg-green-700 text-white disabled:opacity-50 transition-colors"
                @click="approve(d)"
              >Approve again</button>
              <button
                type="button"
                :disabled="busy.has(d.clientId)"
                :aria-label="`Remove ${d.clientId}`"
                class="px-2.5 py-1.5 text-xs rounded-md text-red-600 hover:bg-red-50 dark:text-red-400 dark:hover:bg-red-900/30 disabled:opacity-50 transition-colors"
                @click="remove(d)"
              >Remove</button>
            </div>
            <p v-if="errors[d.clientId]" role="alert" class="w-full text-xs text-red-700 dark:text-red-300">{{ errors[d.clientId] }}</p>
          </li>
        </ul>
      </section>

      <section
        v-if="sharedSecret?.configured"
        aria-labelledby="shared-secret"
        class="rounded-lg bg-white dark:bg-gray-800 border border-gray-200 dark:border-gray-700 p-4 space-y-3"
      >
        <h2 id="shared-secret" class="text-sm font-semibold text-gray-900 dark:text-gray-100">
          Shared secret: {{ sharedSecret.accepted ? 'still accepted' : 'turned off' }}
        </h2>
        <template v-if="sharedSecret.accepted">
          <p class="text-sm text-gray-600 dark:text-gray-300">
            Machines from before have one secret between them. Turning it off makes the server refuse it and close
            the connections that use it. Do that once no machine uses it any more.
          </p>
          <div v-if="sharedSecret.clients.length" class="text-sm text-gray-900 dark:text-gray-100">
            <p>Connected machines that still use it ({{ sharedSecret.clients.length }}):</p>
            <ul class="list-disc pl-5 font-mono text-xs mt-1">
              <li v-for="name in sharedSecret.clients" :key="name" class="break-all">{{ name }}</li>
            </ul>
          </div>
          <p v-else class="text-sm text-gray-600 dark:text-gray-300">No connected machine uses it now. One that is off may still have only the secret.</p>
        </template>
        <p v-else class="text-sm text-gray-600 dark:text-gray-300">
          The server refuses it. <code class="text-xs">authToken</code> can now be removed from the server's configuration.
        </p>
        <button
          type="button"
          :disabled="secretBusy"
          class="px-3 py-1.5 text-xs rounded-md disabled:opacity-50 transition-colors"
          :class="sharedSecret.accepted
            ? 'bg-red-600 hover:bg-red-700 text-white'
            : 'bg-gray-200 hover:bg-gray-300 text-gray-800 dark:bg-gray-700 dark:hover:bg-gray-600 dark:text-gray-100'"
          @click="toggleSecret"
        >{{ sharedSecret.accepted ? 'Turn off the shared secret' : 'Accept it again' }}</button>
        <p v-if="secretError" role="alert" class="text-xs text-red-700 dark:text-red-300">{{ secretError }}</p>
      </section>
    </template>
  </div>
</template>

<script setup>
import { computed, onMounted, reactive, ref, watch } from 'vue';
import {
  SCOPES, allowedScopes, approveDevice, approveMany, changedKeys, defaultScope, errorText, pruneSelection,
  removeDevice, revokeDevice, scopeLabel, selectAll, setSharedSecret, sourceText, splitDevices,
  toggleSelected, turnOffSecretQuestion,
} from '../lib/devices.js';
import { devices, sharedSecret, loaded, loading, loadError, pendingCount, loadDevices } from '../lib/devicesStore.js';
import AddMachine from '../components/AddMachine.vue';
import PendingDevice from '../components/PendingDevice.vue';
import SharedSecretWarning from '../components/SharedSecretWarning.vue';

const chosen = reactive({}); // clientId -> scope picked and not yet applied
const busy = reactive(new Set());
const errors = reactive({}); // clientId -> why its last action failed
const failures = ref([]);
const message = ref('');
const selection = ref({});
const batchBusy = ref(false);
const secretBusy = ref(false);
const secretError = ref('');

const seenKeys = {};
const keysChanged = reactive(new Set());

const groups = computed(() => splitDevices(devices.value));
const selectedCount = computed(() => Object.keys(selection.value).length);
const allSelected = computed(() => selectedCount.value > 0 && selectedCount.value === groups.value.migrated.length);

watch(devices, (list) => {
  for (const id of changedKeys(seenKeys, list)) {
    keysChanged.add(id);
    delete chosen[id];
  }
  selection.value = pruneSelection(selection.value, groups.value.migrated);
}, { immediate: true });

onMounted(loadDevices);

function scopeFor(d) {
  const picked = chosen[d.clientId];
  return picked && allowedScopes(d).includes(picked) ? picked : defaultScope(d);
}

function rowProps(d) {
  return {
    device: d,
    scope: scopeFor(d),
    busy: busy.has(d.clientId),
    keyChanged: keysChanged.has(d.clientId),
    error: errors[d.clientId] || '',
  };
}

function presence(d) {
  if (d.connected) return 'Connected';
  return d.lastSeenAt ? `Last seen ${new Date(d.lastSeenAt).toLocaleString()}` : 'Never connected';
}

/** Runs one action on one machine, then loads the list again. */
async function act(d, action, done) {
  const id = d.clientId;
  busy.add(id);
  delete errors[id];
  message.value = '';
  failures.value = failures.value.filter((f) => f.clientId !== id);
  try {
    await action();
    delete chosen[id];
    message.value = done;
  } catch (err) {
    errors[id] = errorText(err);
    // Also said at the top: the row may be gone after the reload.
    failures.value = [...failures.value, { clientId: id, message: errors[id] }];
  }
  await loadDevices();
  busy.delete(id);
}

function approve(d) {
  const scope = scopeFor(d);
  return act(d, () => approveDevice(d.clientId, scope, d.fingerprint), `Approved ${d.clientId} with “${scopeLabel(scope)}”.`);
}

function changeScope(d) {
  const scope = scopeFor(d);
  return act(d, () => approveDevice(d.clientId, scope, d.fingerprint), `${d.clientId} now has “${scopeLabel(scope)}”.`);
}

function revoke(d) {
  if (!window.confirm(`Revoke ${d.clientId}? It is disconnected and refused until you approve it again.`)) return;
  return act(d, () => revokeDevice(d.clientId), `Revoked ${d.clientId}.`);
}

function remove(d) {
  if (!window.confirm(`Remove ${d.clientId}? The server forgets it and the name becomes free. The machine has to be paired again to come back.`)) return;
  return act(d, () => removeDevice(d.clientId), `Removed ${d.clientId}.`);
}

async function approveSelected() {
  const items = groups.value.migrated
    .filter((d) => selection.value[d.clientId])
    .map((d) => ({ clientId: d.clientId, scope: scopeFor(d), fingerprint: selection.value[d.clientId] }));
  const full = items.filter((i) => i.scope === 'full').length;
  if (!window.confirm(`Approve ${items.length} machine(s): ${full} with “Full access”, ${items.length - full} with “Metrics only”?\n\n${items.map((i) => i.clientId).join(', ')}`)) return;

  batchBusy.value = true;
  message.value = '';
  failures.value = [];
  items.forEach((i) => { busy.add(i.clientId); delete errors[i.clientId]; });
  const result = await approveMany(items);
  result.failed.forEach((f) => { errors[f.clientId] = f.message; });
  failures.value = result.failed;
  if (result.approved.length) message.value = `Approved ${result.approved.length} of ${items.length} machines.`;
  result.approved.forEach((id) => delete chosen[id]);
  await loadDevices();
  items.forEach((i) => busy.delete(i.clientId));
  batchBusy.value = false;
}

async function toggleSecret() {
  const accept = !sharedSecret.value.accepted;
  if (!accept && !window.confirm(turnOffSecretQuestion(sharedSecret.value.clients))) return;
  secretBusy.value = true;
  secretError.value = '';
  try {
    sharedSecret.value = await setSharedSecret(accept);
  } catch (err) {
    secretError.value = errorText(err);
  }
  await loadDevices();
  secretBusy.value = false;
}
</script>
