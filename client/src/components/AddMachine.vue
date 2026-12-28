<template>
  <section aria-labelledby="add-machine" class="rounded-lg bg-white dark:bg-gray-800 border border-gray-200 dark:border-gray-700 p-4 space-y-3">
    <h2 id="add-machine" class="text-sm font-semibold text-gray-900 dark:text-gray-100">Add a machine</h2>

    <div class="flex flex-wrap items-end gap-2">
      <label class="text-xs text-gray-500 dark:text-gray-400">
        Most access it may get
        <select
          v-model="scope"
          class="block mt-1 text-xs rounded-md border border-gray-300 dark:border-gray-600 bg-white dark:bg-gray-900 text-gray-900 dark:text-gray-100 px-2 py-1.5"
        >
          <option v-for="s in SCOPES" :key="s.value" :value="s.value">{{ s.label }}</option>
        </select>
      </label>
      <button
        type="button"
        :disabled="busy"
        class="px-3 py-1.5 text-xs rounded-md bg-indigo-600 hover:bg-indigo-700 text-white disabled:opacity-50 transition-colors"
        @click="getCode"
      >{{ busy ? 'Getting a code…' : 'Get a code' }}</button>
    </div>

    <p v-if="error" role="alert" class="p-3 rounded-md text-sm bg-red-50 text-red-700 dark:bg-red-900/30 dark:text-red-300">{{ error }}</p>

    <template v-if="code">
      <p v-if="left.expired" role="status" class="text-sm text-gray-600 dark:text-gray-300">
        That code has expired. Get a new one.
      </p>
      <div v-else class="space-y-3">
        <div>
          <div class="text-xs text-gray-500 dark:text-gray-400">
            Code for “{{ scopeLabel(code.scope) }}”. It works once and is shown only here.
          </div>
          <div class="font-mono text-3xl sm:text-4xl font-bold tracking-widest text-gray-900 dark:text-gray-100 select-all">{{ code.code }}</div>
          <div class="text-xs text-gray-500 dark:text-gray-400">Expires in <span class="font-mono">{{ left.text }}</span></div>
        </div>
        <div>
          <div class="text-xs text-gray-500 dark:text-gray-400 mb-1">On the machine, run:</div>
          <div class="flex flex-wrap items-center gap-2">
            <code class="min-w-0 break-all rounded-md bg-gray-100 dark:bg-gray-900 px-3 py-2 font-mono text-xs text-gray-900 dark:text-gray-100 select-all">{{ command }}</code>
            <button
              type="button"
              class="px-3 py-1.5 text-xs rounded-md bg-gray-200 hover:bg-gray-300 text-gray-800 dark:bg-gray-700 dark:hover:bg-gray-600 dark:text-gray-100 transition-colors"
              @click="copy"
            >Copy command</button>
            <span role="status" class="text-xs text-gray-600 dark:text-gray-300">{{ copied }}</span>
          </div>
        </div>
      </div>
    </template>
  </section>
</template>

<script setup>
import { computed, onUnmounted, ref } from 'vue';
import { SCOPES, countdown, createCode, errorText, pairCommand, scopeLabel } from '../lib/devices.js';

const scope = ref('reporting');
const code = ref(null);
const busy = ref(false);
const error = ref('');
const copied = ref('');
const now = ref(Date.now());

const left = computed(() => countdown(code.value.expiresAt, now.value));
const command = computed(() => pairCommand(window.location.origin, code.value.code));

const timer = setInterval(() => { now.value = Date.now(); }, 1000);
onUnmounted(() => clearInterval(timer));

async function getCode() {
  busy.value = true;
  error.value = '';
  copied.value = '';
  try {
    const answer = await createCode(scope.value);
    now.value = Date.now();
    code.value = answer;
  } catch (err) {
    error.value = errorText(err);
  }
  busy.value = false;
}

async function copy() {
  try {
    await navigator.clipboard.writeText(command.value);
    copied.value = 'Copied.';
  } catch {
    copied.value = 'Could not copy. Select the command and copy it yourself.';
  }
}
</script>
