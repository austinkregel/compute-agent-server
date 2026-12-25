<template>
  <div class="max-w-7xl mx-auto px-4 sm:px-6 lg:px-8 py-6 space-y-6">
    <div>
      <h1 class="text-lg font-semibold text-gray-900 dark:text-gray-100">Device Reports</h1>
      <p class="text-sm text-gray-500 dark:text-gray-400 mt-1">
        Diagnostics that people sent from their Sunday devices, with Settings › Diagnostics report ›
        Send report. They hold full logs, network names and serial numbers.
        <template v-if="keep">The newest {{ keep }} are kept.</template>
      </p>
    </div>

    <button
      @click="load"
      type="button"
      :disabled="loading"
      class="px-3 py-2 text-xs rounded-md bg-indigo-600 hover:bg-indigo-700 text-white disabled:opacity-50 transition-colors"
    >{{ loading ? 'Loading…' : 'Refresh' }}</button>

    <div v-if="error" class="p-3 rounded-md text-sm bg-red-50 text-red-700 dark:bg-red-900/30 dark:text-red-300">
      {{ error }}
    </div>

    <div class="rounded-lg bg-white dark:bg-gray-800 border border-gray-200 dark:border-gray-700 overflow-hidden">
      <div class="overflow-x-auto">
        <table class="min-w-full text-xs">
          <thead class="bg-gray-50 dark:bg-gray-900/50">
            <tr class="text-left text-gray-500 dark:text-gray-400">
              <th class="px-3 py-2 font-medium">Received</th>
              <th class="px-3 py-2 font-medium">Sent by</th>
              <th class="px-3 py-2 font-medium">From</th>
              <th class="px-3 py-2 font-medium">Program</th>
              <th class="px-3 py-2 font-medium">Size</th>
              <th class="px-3 py-2"></th>
            </tr>
          </thead>
          <tbody class="divide-y divide-gray-200 dark:divide-gray-700">
            <tr v-if="!reports.length && !loading && !error">
              <td colspan="6" class="px-3 py-6 text-center text-gray-500 dark:text-gray-400">
                No reports yet.
              </td>
            </tr>
            <tr v-for="r in reports" :key="r.name">
              <td class="px-3 py-2 whitespace-nowrap">
                <router-link
                  :to="`/admin/reports/${encodeURIComponent(r.name)}`"
                  class="font-medium text-indigo-600 hover:underline dark:text-indigo-400"
                >{{ new Date(r.receivedAt).toLocaleString() }}</router-link>
              </td>
              <td class="px-3 py-2 text-gray-900 dark:text-gray-100">{{ r.sentBy || '—' }}</td>
              <td class="px-3 py-2 font-mono text-gray-600 dark:text-gray-300">{{ r.remote || '—' }}</td>
              <td class="px-3 py-2 font-mono text-gray-600 dark:text-gray-300">{{ r.userAgent || '—' }}</td>
              <td class="px-3 py-2 whitespace-nowrap text-gray-600 dark:text-gray-300">{{ formatBytes(r.bytes) }}</td>
              <td class="px-3 py-2 text-right">
                <a :href="reportUrl(r.name)" class="text-indigo-600 hover:underline dark:text-indigo-400">Download</a>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </div>
</template>

<script setup>
import { onMounted, ref } from 'vue';
import { formatBytes, listReports, reportUrl } from '../lib/deviceReports.js';

const reports = ref([]);
const keep = ref(0);
const loading = ref(false);
const error = ref('');

async function load() {
  loading.value = true;
  error.value = '';
  try {
    const list = await listReports();
    reports.value = list.reports;
    keep.value = list.keep;
  } catch (err) {
    error.value = err.message;
  } finally {
    loading.value = false;
  }
}

onMounted(load);
</script>
