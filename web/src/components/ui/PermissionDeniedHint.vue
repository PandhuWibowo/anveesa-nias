<script setup lang="ts">
// Shown next to a query error. When the database refused a table
// ("permission denied for table orders"), offer to request access on the
// My access page with the table and privilege already filled in.
import { computed } from 'vue'
import { parsePermissionError } from '@/composables/useTableAccess'

const props = defineProps<{ error?: string | null; database?: string }>()
const hit = computed(() => (props.error ? parsePermissionError(props.error) : null))
const to = computed(() => ({
  name: 'my-access',
  query: { table: hit.value?.table ?? '', priv: hit.value?.priv ?? 'SELECT', ...(props.database ? { database: props.database } : {}) },
}))
</script>

<template>
  <router-link v-if="hit" :to="to" class="pdh">Request access to {{ hit.table }}</router-link>
</template>

<style scoped>
.pdh {
  margin-left: auto;
  flex-shrink: 0;
  font-size: 12.5px;
  font-weight: 500;
  color: var(--accent);
  white-space: nowrap;
  text-decoration: none;
}
.pdh:hover { text-decoration: underline; }
</style>
