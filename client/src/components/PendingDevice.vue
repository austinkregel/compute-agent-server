<template>
  <li class="p-4 flex flex-wrap items-start gap-x-6 gap-y-3">
    <div class="flex items-start gap-3 min-w-0 flex-1 basis-64">
      <input
        v-if="selectable"
        type="checkbox"
        :checked="selected"
        :disabled="busy"
        :aria-label="`Select ${device.clientId}`"
        class="mt-1 h-4 w-4 shrink-0 accent-indigo-600"
        @change="$emit('toggle')"
      />
      <div class="min-w-0 space-y-1">
        <h3 class="text-sm font-semibold text-gray-900 dark:text-gray-100 break-all">{{ device.clientId }}</h3>
        <p class="text-xs text-gray-600 dark:text-gray-300">{{ sourceText(device) }}</p>
        <p class="text-xs text-gray-500 dark:text-gray-400">
          {{ new Date(device.createdAt).toLocaleString() }} · {{ device.connected ? 'connected' : 'not connected' }}
        </p>
        <p v-if="keyChanged" class="text-xs font-medium text-red-700 dark:text-red-300">
          <span aria-hidden="true">⚠</span> This machine registered a new key while you were on this page. Compare the number again.
        </p>
        <SharedSecretWarning v-if="device.sharedSecretPresent" />
      </div>
    </div>

    <div>
      <div class="text-xs text-gray-500 dark:text-gray-400">Check number</div>
      <div class="font-mono text-3xl font-bold tracking-wider whitespace-nowrap text-gray-900 dark:text-gray-100">{{ device.checkNumber }}</div>
    </div>

    <div class="flex flex-wrap items-end gap-2">
      <label class="text-xs text-gray-500 dark:text-gray-400">
        Access
        <select
          :value="scope"
          :disabled="busy"
          class="block mt-1 w-44 text-xs rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 text-gray-900 dark:text-gray-100 px-2 py-1.5"
          @change="$emit('update:scope', $event.target.value)"
        >
          <option v-for="s in SCOPES" :key="s.value" :value="s.value" :disabled="!allowedScopes(device).includes(s.value)">
            {{ s.label }}{{ allowedScopes(device).includes(s.value) ? '' : ' (not allowed)' }}
          </option>
        </select>
      </label>
      <button
        type="button"
        :disabled="busy"
        :aria-label="`Approve ${device.clientId}`"
        class="px-3 py-1.5 text-xs rounded-md bg-green-600 hover:bg-green-700 text-white disabled:opacity-50 transition-colors"
        @click="$emit('approve')"
      >{{ busy ? 'Working…' : 'Approve' }}</button>
      <button
        type="button"
        :disabled="busy"
        :aria-label="`Remove ${device.clientId}`"
        class="px-2.5 py-1.5 text-xs rounded-md text-red-600 hover:bg-red-50 dark:text-red-400 dark:hover:bg-red-900/30 disabled:opacity-50 transition-colors"
        @click="$emit('remove')"
      >Remove</button>
    </div>

    <p v-if="error" role="alert" class="w-full text-xs text-red-700 dark:text-red-300">{{ error }}</p>
  </li>
</template>

<script setup>
import { SCOPES, allowedScopes, sourceText } from '../lib/devices.js';
import SharedSecretWarning from './SharedSecretWarning.vue';

defineProps({
  device: { type: Object, required: true },
  scope: { type: String, required: true },
  selectable: { type: Boolean, default: false },
  selected: { type: Boolean, default: false },
  busy: { type: Boolean, default: false },
  keyChanged: { type: Boolean, default: false },
  error: { type: String, default: '' },
});
defineEmits(['update:scope', 'toggle', 'approve', 'remove']);
</script>
