<template>
  <div class="max-w-7xl mx-auto px-4 sm:px-6 lg:px-8 py-6 space-y-4">
    <div class="flex flex-wrap items-baseline gap-x-4 gap-y-1">
      <router-link to="/admin/reports" class="text-xs text-indigo-600 hover:underline dark:text-indigo-400">← All reports</router-link>
      <h1 class="text-sm font-semibold font-mono break-all text-gray-900 dark:text-gray-100">{{ name }}</h1>
      <a :href="reportUrl(name)" class="text-xs text-indigo-600 hover:underline dark:text-indigo-400">Download</a>
    </div>

    <p v-if="loading" class="text-sm text-gray-500 dark:text-gray-400">Loading…</p>
    <div v-if="error" class="p-3 rounded-md text-sm bg-red-50 text-red-700 dark:bg-red-900/30 dark:text-red-300">
      {{ error }}
    </div>

    <template v-if="sections.length">
      <div class="flex flex-wrap items-center gap-2">
        <select
          v-model="chosen"
          aria-label="Section"
          class="text-xs rounded-md border border-gray-300 dark:border-gray-600 dark:bg-gray-900 dark:text-gray-100 px-3 py-2"
        >
          <option :value="-1">Whole report</option>
          <option v-for="(s, i) in sections" :key="i" :value="i">{{ s.name }} ({{ s.lines.length }})</option>
        </select>
        <input
          v-model="typed"
          type="search"
          aria-label="Only lines with"
          placeholder="Only lines with…"
          class="w-72 text-xs rounded-md border border-gray-300 dark:border-gray-600 dark:bg-gray-900 dark:text-gray-100 px-3 py-2"
        />
        <span class="text-xs text-gray-500 dark:text-gray-400">{{ lines.length }} line{{ lines.length === 1 ? '' : 's' }}</span>
      </div>

      <!-- The browser skips the groups that are off the screen, and its own search
           still finds what is in them. -->
      <div class="rounded-lg border border-gray-200 dark:border-gray-700 bg-white dark:bg-gray-800 p-3 font-mono text-xs leading-4 text-gray-800 dark:text-gray-200">
        <p v-if="!lines.length" class="text-gray-500 dark:text-gray-400">No lines with that.</p>
        <div v-for="group in groups" :key="group[0].number" class="lines" :style="{ containIntrinsicBlockSize: `auto ${group.length}rem` }">
          <div v-for="line in group" :key="line.number" class="flex gap-3">
            <span class="w-14 shrink-0 text-right select-none text-gray-400 dark:text-gray-500">{{ line.number }}</span>
            <span class="min-w-0 whitespace-pre-wrap break-words">{{ line.text }}</span>
          </div>
        </div>
      </div>
      <button
        v-if="lines.length > upTo"
        @click="upTo += STEP"
        type="button"
        class="px-3 py-2 text-xs rounded-md bg-indigo-600 hover:bg-indigo-700 text-white transition-colors"
      >Show more ({{ upTo }} of {{ lines.length }} lines are shown)</button>
    </template>
  </div>
</template>

<script setup>
import { computed, onUnmounted, ref, shallowRef, watch } from 'vue';
import { useRoute } from 'vue-router';
import { chunk, matchLines, readReport, reportUrl, splitSections } from '../lib/deviceReports.js';

const GROUP = 100;
// Every line is a few elements, so the page gets this many at a time.
const STEP = 5000;

const route = useRoute();
const name = computed(() => String(route.params.name || ''));
const sections = shallowRef([]);
const chosen = ref(0);
const typed = ref('');
const filter = ref('');
const loading = ref(false);
const error = ref('');

const shown = computed(() => (chosen.value < 0 ? sections.value : sections.value.slice(chosen.value, chosen.value + 1)));
const lines = computed(() => matchLines(shown.value, filter.value));
const upTo = ref(STEP);
const groups = computed(() => chunk(lines.value.slice(0, upTo.value), GROUP));
watch(lines, () => { upTo.value = STEP; });

// Not at every key: the whole report is searched.
let timer;
watch(typed, (words) => {
  clearTimeout(timer);
  timer = setTimeout(() => { filter.value = words; }, 200);
});
onUnmounted(() => clearTimeout(timer));

watch(name, async (wanted) => {
  sections.value = [];
  if (!wanted) return;
  loading.value = true;
  error.value = '';
  try {
    const text = await readReport(wanted);
    if (wanted !== name.value) return;
    sections.value = splitSections(text);
    // The summary comes first of what is worth reading.
    chosen.value = Math.max(0, sections.value.findIndex((s) => s.name === 'summary'));
    if (!sections.value.length) error.value = 'This report is empty.';
  } catch (err) {
    if (wanted === name.value) error.value = err.message;
  } finally {
    if (wanted === name.value) loading.value = false;
  }
}, { immediate: true });
</script>

<style scoped>
.lines {
  content-visibility: auto;
}
</style>
