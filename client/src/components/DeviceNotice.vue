<template>
  <div role="status" class="rounded-lg bg-amber-50 dark:bg-amber-900/20 border border-amber-200 dark:border-amber-800 px-4 py-3">
    <p class="text-sm font-medium text-amber-800 dark:text-amber-300">{{ restriction.label }}</p>
    <p class="text-sm text-amber-800 dark:text-amber-300 mt-1">{{ restriction.reason }}</p>
  </div>
</template>

<script setup>
defineProps({ restriction: { type: Object, required: true } });
</script>
