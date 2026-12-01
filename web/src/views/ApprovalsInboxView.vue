<script setup lang="ts">
// Approvals — one inbox for every kind of request that needs a review: SQL
// requests, change sets, data script runs and table access. Each kind keeps
// its own page for details and actions; rows here open that page.
import { ref, computed, onMounted } from 'vue'
import axios from 'axios'
import { useToast } from '@/composables/useToast'
import { readableError } from '@/utils/httpError'
import EmptyState from '@/components/ui/EmptyState.vue'

type Kind = 'sql' | 'change_set' | 'data_script' | 'table_access'

interface InboxItem {
  kind: Kind
  id: number
  title: string
  status: string
  conn_id: number
  connection: string
  database: string
  requester: string
  requester_id: number
  current_step: number
  created_at: string
}

const KIND: Record<Kind, { label: string; to: (it: InboxItem) => Record<string, unknown> }> = {
  sql: { label: 'SQL request', to: (it) => ({ name: 'sql-requests', query: { id: String(it.id) } }) },
  change_set: { label: 'Change set', to: (it) => ({ name: 'change-sets', query: { id: String(it.id) } }) },
  data_script: { label: 'Data script run', to: (it) => ({ name: 'data-script-requests', query: { id: String(it.id) } }) },
  table_access: { label: 'Table access', to: (it) => ({ name: 'table-access', query: { conn: String(it.conn_id) } }) },
}

const STATUS: Record<string, { label: string; badge: string }> = {
  pending_review: { label: 'Waiting for review', badge: 'badge--warning' },
  pending: { label: 'Waiting for review', badge: 'badge--warning' },
  draft: { label: 'Changes requested', badge: 'badge--default' },
  approved: { label: 'Approved, not run yet', badge: 'badge--info' },
  executing: { label: 'Running', badge: 'badge--info' },
  in_approval: { label: 'In approval workflow', badge: 'badge--info' },
}

const toast = useToast()
const waiting = ref<InboxItem[]>([])
const mine = ref<InboxItem[]>([])
const loading = ref(false)
const loaded = ref(false)
const tab = ref<'waiting' | 'mine'>('waiting')
const kindFilter = ref<'' | Kind>('')

async function load() {
  loading.value = true
  try {
    const { data } = await axios.get<{ waiting: InboxItem[]; mine: InboxItem[] }>('/api/approvals/inbox')
    waiting.value = data.waiting ?? []
    mine.value = data.mine ?? []
    if (!loaded.value && !waiting.value.length && mine.value.length) tab.value = 'mine'
    loaded.value = true
  } catch (e) {
    toast.error(readableError(e, { action: 'Load approvals' }))
  } finally {
    loading.value = false
  }
}
onMounted(load)

const list = computed(() => (tab.value === 'waiting' ? waiting.value : mine.value).filter((it) => !kindFilter.value || it.kind === kindFilter.value))
const counts = computed(() => {
  const src = tab.value === 'waiting' ? waiting.value : mine.value
  const c: Partial<Record<Kind, number>> = {}
  for (const it of src) c[it.kind] = (c[it.kind] ?? 0) + 1
  return c
})

function ago(ts: string) {
  if (!ts) return ''
  const d = new Date(ts.includes('T') || ts.endsWith('Z') ? ts : ts.replace(' ', 'T') + 'Z')
  const s = Math.round((Date.now() - d.getTime()) / 1000)
  if (Number.isNaN(s)) return ts
  if (s < 3600) return `${Math.max(1, Math.floor(s / 60))}m ago`
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`
  return `${Math.floor(s / 86400)}d ago`
}
</script>

<template>
  <div class="page-shell">
    <div class="page-scroll">
      <div class="page-stack">
        <section class="page-hero">
          <div class="page-hero__content">
            <div class="page-title">Approvals</div>
            <div class="page-subtitle">Everything waiting for a review in one place: SQL requests, change sets, data script runs and table access. Open a row to review it on its own page.</div>
          </div>
          <div class="page-hero__actions">
            <button class="base-btn base-btn--ghost base-btn--sm" :disabled="loading" @click="load">Refresh</button>
          </div>
        </section>

        <div class="page-tabs" role="tablist">
          <button class="page-tab" :class="{ 'is-active': tab === 'waiting' }" role="tab" @click="tab = 'waiting'">
            Waiting for me<span v-if="waiting.length" class="ap-count">{{ waiting.length }}</span>
          </button>
          <button class="page-tab" :class="{ 'is-active': tab === 'mine' }" role="tab" @click="tab = 'mine'">
            My open requests<span v-if="mine.length" class="ap-count ap-count--quiet">{{ mine.length }}</span>
          </button>
        </div>

        <div class="ap-filters" role="radiogroup" aria-label="Kind">
          <button :class="{ on: kindFilter === '' }" @click="kindFilter = ''">All</button>
          <button v-for="(k, key) in KIND" :key="key" :class="{ on: kindFilter === key }" @click="kindFilter = key">
            {{ k.label }}<span v-if="counts[key]"> {{ counts[key] }}</span>
          </button>
        </div>

        <div v-if="loading && !loaded" class="ap-loading">Loading…</div>
        <EmptyState
          v-else-if="!list.length"
          icon="check"
          :title="tab === 'waiting' ? 'Nothing waiting for you' : 'You have no open requests'"
          :text="tab === 'waiting' ? 'Requests you can approve show up here as soon as they are submitted.' : 'Requests you submit stay here until they are approved, run or declined.'"
          compact
        />
        <div v-else class="page-panel ap-list">
          <router-link v-for="it in list" :key="`${it.kind}-${it.id}`" :to="KIND[it.kind].to(it)" class="ap-row">
            <span class="badge badge--default ap-kind">{{ KIND[it.kind].label }}</span>
            <span class="ap-main">
              <span class="ap-title">{{ it.title }}</span>
              <span class="ap-meta">
                <template v-if="tab === 'waiting'">{{ it.requester || 'Someone' }} · </template>{{ it.connection }}<template v-if="it.database"> / {{ it.database }}</template>
                <template v-if="it.current_step"> · step {{ it.current_step }}</template> · {{ ago(it.created_at) }}
              </span>
            </span>
            <span class="badge" :class="STATUS[it.status]?.badge ?? 'badge--default'">{{ STATUS[it.status]?.label ?? it.status }}</span>
            <span class="ap-go" aria-hidden="true">›</span>
          </router-link>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.ap-count { margin-left: 6px; font-size: 11.5px; padding: 0 6px; border-radius: 6px; background: var(--warning-bg); color: var(--warning); }
.ap-count--quiet { background: var(--surface-2); color: var(--muted); }
.ap-filters { display: flex; flex-wrap: wrap; gap: 6px; }
.ap-filters button { border: 1px solid var(--border-2); background: transparent; color: var(--text-2); font: inherit; font-size: 12.5px; padding: 4px 10px; border-radius: 8px; cursor: pointer; }
.ap-filters button.on { background: var(--accent-bg); border-color: var(--accent); color: var(--accent); }
.ap-filters button span { margin-left: 4px; color: var(--muted); font-variant-numeric: tabular-nums; }
.ap-loading { padding: 40px; text-align: center; color: var(--muted); }
.ap-list { display: flex; flex-direction: column; overflow: hidden; }
.ap-row { display: flex; align-items: center; gap: 12px; padding: 12px 16px; border-top: 1px solid var(--border); color: var(--text); text-decoration: none; min-width: 0; }
.ap-row:first-child { border-top: 0; }
.ap-row:hover { background: var(--hover); }
.ap-kind { flex-shrink: 0; width: 116px; justify-content: center; text-align: center; }
.ap-main { display: flex; flex-direction: column; gap: 2px; min-width: 0; flex: 1; }
.ap-title { font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ap-meta { font-size: 12.5px; color: var(--muted); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ap-go { color: var(--muted); font-size: 18px; }
@media (max-width: 640px) {
  .ap-row { flex-wrap: wrap; }
  .ap-kind { width: auto; }
}
</style>
