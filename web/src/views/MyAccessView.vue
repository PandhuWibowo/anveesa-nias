<script setup lang="ts">
// My access — what my own database login can do on each table (R C U D), and
// requests for what it can't. Backed by GET /api/connections/{id}/table-access/me.
import { ref, computed, watch, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useConnections } from '@/composables/useConnections'
import { useToast } from '@/composables/useToast'
import { readableError } from '@/utils/httpError'
import ConnectionGate from '@/components/ui/ConnectionGate.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import {
  PRIVS, STATUS_LABEL, STATUS_BADGE, tableAccessApi, describeSources, timeAgo,
  type MyAccess, type MyTable, type Priv, type AccessRequest,
} from '@/composables/useTableAccess'

const props = defineProps<{ activeConnId: number | null }>()
const emit = defineEmits<{ (e: 'set-conn', id: number): void }>()
const { connections } = useConnections()
const toast = useToast()
const route = useRoute()
const router = useRouter()

const SUPPORTED = ['postgres', 'mysql', 'mariadb']
const activeConn = computed(() => connections.value.find((c) => c.id === props.activeConnId) ?? null)
const isSupported = computed(() => !!activeConn.value && SUPPORTED.includes(activeConn.value.driver))

const data = ref<MyAccess | null>(null)
const loading = ref(false)
const loadError = ref('')
const database = ref('')
const tab = ref<'tables' | 'requests'>('tables')

const requests = ref<AccessRequest[]>([])
const loadingRequests = ref(false)

// ── Loading ───────────────────────────────────────────────────────

async function load() {
  if (!props.activeConnId || !isSupported.value) return
  loading.value = true
  loadError.value = ''
  try {
    data.value = await tableAccessApi.me(props.activeConnId, database.value || undefined)
    database.value = data.value.database
  } catch (e) {
    data.value = null
    loadError.value = readableError(e, { action: 'Load your access', fallback: 'Could not read access from the database' })
  } finally {
    loading.value = false
  }
}

async function loadRequests() {
  if (!props.activeConnId || !isSupported.value) return
  loadingRequests.value = true
  try {
    requests.value = await tableAccessApi.myRequests(props.activeConnId)
  } catch (e) {
    toast.error(readableError(e, { action: 'Load your requests' }))
  } finally {
    loadingRequests.value = false
  }
}

async function refresh() {
  await Promise.all([load(), loadRequests()])
}

watch(() => props.activeConnId, () => {
  database.value = ''
  cart.value = {}
  refresh()
})
onMounted(async () => {
  if (typeof route.query.database === 'string') database.value = route.query.database
  await refresh()
  applyDeepLink()
})
// The connection list may still be loading on first visit.
watch(isSupported, async (ok) => {
  if (ok && !data.value && !loading.value) {
    await refresh()
    applyDeepLink()
  }
})

// ?table=orders&priv=SELECT (from a "permission denied" error) pre-fills a request.
function applyDeepLink() {
  const name = typeof route.query.table === 'string' ? route.query.table : ''
  if (!name || !data.value) return
  const priv = (typeof route.query.priv === 'string' ? route.query.priv.toUpperCase() : 'SELECT') as Priv
  const t = data.value.tables.find((x) => `${x.schema}.${x.name}` === name || x.name === name)
  router.replace({ query: {} })
  if (!t) {
    toast.info(`Table ${name} was not found in ${data.value.database}`)
    return
  }
  search.value = t.name
  filter.value = 'all'
  if (data.value.identity.can_request && !hasPriv(t, priv)) {
    toggleCart(t, priv)
    openDrawer()
  }
}

// ── Table list ────────────────────────────────────────────────────

const search = ref('')
const filter = ref<'accessible' | 'none' | 'all'>('all')
const schemaFilter = ref('')
const limit = ref(200)

const key = (t: { schema: string; name: string }) => `${t.schema}.${t.name}`
const hasPriv = (t: MyTable, p: Priv) => !!t.privileges[p]?.has && t.schema_usage
const hasAny = (t: MyTable) => PRIVS.some((p) => hasPriv(t, p.key))
const isPending = (t: MyTable, p: Priv) => t.pending.includes(p)
const missing = (t: MyTable) => PRIVS.map((p) => p.key).filter((p) => !hasPriv(t, p) && !isPending(t, p))

const schemas = computed(() => [...new Set((data.value?.tables ?? []).map((t) => t.schema))])
const showSchema = computed(() => schemas.value.length > 1 || (data.value?.connection.driver ?? '') === 'postgres')

const counts = computed(() => {
  const list = data.value?.tables ?? []
  const accessible = list.filter(hasAny).length
  return { all: list.length, accessible, none: list.length - accessible }
})

const filtered = computed(() => {
  const q = search.value.trim().toLowerCase()
  return (data.value?.tables ?? []).filter((t) => {
    if (schemaFilter.value && t.schema !== schemaFilter.value) return false
    if (filter.value === 'accessible' && !hasAny(t)) return false
    if (filter.value === 'none' && hasAny(t)) return false
    if (q && !key(t).toLowerCase().includes(q) && !(t.comment ?? '').toLowerCase().includes(q)) return false
    return true
  })
})
const visible = computed(() => filtered.value.slice(0, limit.value))
watch([search, filter, schemaFilter], () => { limit.value = 200 })

function sourceLine(t: MyTable): string {
  if (!t.schema_usage && PRIVS.some((p) => t.privileges[p.key]?.has)) return 'Missing access to the schema'
  const firsts = PRIVS.map((p) => t.privileges[p.key]).filter((s) => s?.has)
  if (!firsts.length) return ''
  return describeSources(firsts[0])
}

function pillTitle(t: MyTable, p: (typeof PRIVS)[number]): string {
  if (hasPriv(t, p.key)) return `${p.label}: yes — ${describeSources(t.privileges[p.key])}`
  if (isPending(t, p.key)) return `${p.label}: requested, waiting for review`
  if (t.privileges[p.key]?.has && !t.schema_usage) return `${p.label}: granted, but your login can't use schema ${t.schema} yet`
  if (!data.value?.identity.can_request) return `${p.label}: no`
  return inCart(t, p.key) ? `${p.label}: will be requested — click to remove` : `${p.label}: no — click to request`
}

const kindLabel: Record<string, string> = { view: 'view', matview: 'materialized view', foreign: 'foreign', partitioned: 'partitioned' }

function fmtRows(n: number) {
  if (!n) return '—'
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}k`
  return String(n)
}

// ── Cart ──────────────────────────────────────────────────────────

const cart = ref<Record<string, { schema: string; table: string; privs: Priv[] }>>({})
const cartList = computed(() => Object.values(cart.value).filter((c) => c.privs.length))
const inCart = (t: MyTable, p: Priv) => !!cart.value[key(t)]?.privs.includes(p)

function toggleCart(t: MyTable, p: Priv) {
  if (!data.value?.identity.can_request || hasPriv(t, p) || isPending(t, p)) return
  const k = key(t)
  const entry = cart.value[k] ?? { schema: t.schema, table: t.name, privs: [] }
  entry.privs = entry.privs.includes(p) ? entry.privs.filter((x) => x !== p) : PRIVS.map((x) => x.key).filter((x) => x === p || entry.privs.includes(x))
  if (entry.privs.length) cart.value = { ...cart.value, [k]: entry }
  else {
    const next = { ...cart.value }
    delete next[k]
    cart.value = next
  }
}

function rowChecked(t: MyTable) {
  return !!cart.value[key(t)]?.privs.length
}
function toggleRow(t: MyTable) {
  if (rowChecked(t)) {
    const next = { ...cart.value }
    delete next[key(t)]
    cart.value = next
    return
  }
  const want = missing(t)
  // Default to read access: it is what most requests are about.
  const privs: Priv[] = want.includes('SELECT') ? ['SELECT'] : want.slice(0, 1)
  if (privs.length) cart.value = { ...cart.value, [key(t)]: { schema: t.schema, table: t.name, privs } }
}

const selectable = computed(() => visible.value.filter((t) => missing(t).length > 0))
const allVisibleChecked = computed(() => selectable.value.length > 0 && selectable.value.every(rowChecked))
function toggleAllVisible() {
  if (allVisibleChecked.value) {
    const next = { ...cart.value }
    for (const t of selectable.value) delete next[key(t)]
    cart.value = next
  } else {
    for (const t of selectable.value) if (!rowChecked(t)) toggleRow(t)
  }
}

const cartSummary = computed(() => {
  const n = cartList.value.length
  const per = PRIVS.map((p) => ({ letter: p.letter, count: cartList.value.filter((c) => c.privs.includes(p.key)).length })).filter((x) => x.count)
  return { n, per }
})

// ── Request drawer ────────────────────────────────────────────────

const drawerOpen = ref(false)
const reason = ref('')
const sending = ref(false)

function openDrawer() {
  if (cartList.value.length) drawerOpen.value = true
}

const tableByKey = computed(() => new Map((data.value?.tables ?? []).map((t) => [key(t), t])))

function drawerToggle(k: string, p: Priv) {
  const t = tableByKey.value.get(k)
  if (t) toggleCart(t, p)
}

function applyPreset(preset: 'read' | 'write') {
  const wanted: Priv[] = preset === 'read' ? ['SELECT'] : ['SELECT', 'INSERT', 'UPDATE', 'DELETE']
  const next = { ...cart.value }
  for (const [k, c] of Object.entries(next)) {
    const t = tableByKey.value.get(k)
    if (!t) continue
    const privs = wanted.filter((p) => !hasPriv(t, p) && !isPending(t, p))
    if (privs.length) next[k] = { ...c, privs }
  }
  cart.value = next
}

const reasonOk = computed(() => reason.value.trim().length >= 10)

async function sendRequest() {
  if (!props.activeConnId || !data.value || !reasonOk.value || !cartList.value.length) return
  sending.value = true
  try {
    const req = await tableAccessApi.createRequest(props.activeConnId, {
      database: data.value.database,
      reason: reason.value.trim(),
      items: cartList.value.map((c) => ({ schema: c.schema, table: c.table, privileges: c.privs })),
    })
    toast.success(`Request #${req.id} sent — you'll get a notification when it's reviewed`)
    cart.value = {}
    reason.value = ''
    drawerOpen.value = false
    await refresh()
  } catch (e) {
    toast.error(readableError(e, { action: 'Send request' }))
  } finally {
    sending.value = false
  }
}

async function cancelRequest(r: AccessRequest) {
  if (!props.activeConnId) return
  try {
    await tableAccessApi.cancelRequest(props.activeConnId, r.id)
    toast.success(`Request #${r.id} cancelled`)
    await refresh()
  } catch (e) {
    toast.error(readableError(e, { action: 'Cancel request' }))
  }
}

// Link a reviewer can open straight on the request in Table access (/table-access?conn=&request=).
async function copyRequestLink(r: AccessRequest) {
  if (!props.activeConnId) return
  const href = router.resolve({ name: 'table-access', query: { conn: String(props.activeConnId), request: String(r.id) } }).href
  const url = new URL(href, window.location.origin).toString()
  try {
    await navigator.clipboard.writeText(url)
    toast.success(`Link to request #${r.id} copied — send it to a reviewer`)
  } catch {
    window.prompt('Copy this link', url)
  }
}

const pendingCount = computed(() => requests.value.filter((r) => r.status === 'pending' || r.status === 'in_approval').length)

const cannotRequestText = computed(() => {
  switch (data.value?.identity.reason) {
    case 'shared_login':
      return `Your queries run as ${data.value?.identity.db_user || 'the login'}, the database user saved in this connection. Everyone who uses this connection without a database user of their own runs as it too, so a grant would open the table to all of them. To request tables, ask an admin to link a database user of your own to your Nias account (Settings › Users), or create a private connection with your own database user.`
    case 'no_login':
      return "You don't have a database login on this connection yet. Ask an admin to set one up for you."
    case 'login_not_found':
      return 'Your database login was not found on the server. Ask an admin to check it.'
  }
  return ''
})

function itemLetters(privs: Priv[]) {
  return PRIVS.filter((p) => privs.includes(p.key)).map((p) => p.letter).join(' ')
}
</script>

<template>
  <div class="page-shell ma">
    <div class="page-scroll">
      <div class="page-stack">
        <section class="page-hero">
          <div class="page-hero__content">
            <div class="page-title">My access</div>
            <div class="page-subtitle">
              Which tables your database login can read and change, and which it can't. Ask for what you're missing; an admin grants it on the database.
            </div>
          </div>
          <div v-if="isSupported" class="page-hero__actions">
            <select v-if="(data?.databases.length ?? 0) > 1" v-model="database" class="base-select ma-db" aria-label="Database" @change="load">
              <option v-for="d in data?.databases" :key="d" :value="d">{{ d }}</option>
            </select>
            <button class="base-btn base-btn--ghost base-btn--sm" :disabled="loading" @click="refresh">Refresh</button>
          </div>
        </section>

        <ConnectionGate
          v-if="!isSupported"
          :drivers="['postgres', 'mysql', 'mariadb']"
          label="PostgreSQL or MySQL"
          short="database"
          purpose="to see which tables you can access"
          icon="lock"
          @select="(id: number) => emit('set-conn', id)"
        />

        <EmptyState v-else-if="loadError && !data" icon="lock" title="Couldn't read your access" :text="loadError" action-label="Try again" @action="load" />

        <div v-else-if="loading && !data" class="ma-loading">Reading privileges from the database…</div>

        <template v-else-if="data">
          <!-- Identity -->
          <section class="page-panel ma-id">
            <div class="ma-id__main">
              <div class="ma-id__label">Signed in to the database as</div>
              <div class="ma-id__login">
                <span class="mono">{{ data.identity.db_user || '—' }}<template v-if="data.identity.host">@{{ data.identity.host }}</template></span>
                <span v-if="data.identity.login_source === 'private_owner'" class="badge badge--success" title="The database user of a private connection you own">Your private connection</span>
                <span v-else-if="data.identity.has_personal_login" class="badge badge--success" title="A database user linked to your Nias account">Your own database user</span>
                <span v-else-if="data.identity.reason === 'shared_login'" class="badge badge--warning" title="The database user saved in the connection, used by everyone without one of their own">Connection's database user</span>
                <span v-if="data.identity.is_superuser" class="badge badge--info">Superuser</span>
              </div>
              <div class="ma-id__roles">
                <span class="ma-id__label">Roles</span>
                <template v-if="data.identity.roles.length">
                  <span
                    v-for="r in data.identity.roles"
                    :key="r"
                    class="ma-chip"
                    :title="data.identity.direct_roles.includes(r) ? 'Granted to you directly' : 'Inherited through another role'"
                  >{{ r }}</span>
                </template>
                <span v-else class="ma-muted">None — every table below is granted to your login directly</span>
              </div>
            </div>
            <div class="page-metrics ma-id__metrics">
              <div class="page-metric">
                <div class="page-metric__value">{{ data.summary.accessible }}<span class="ma-of"> / {{ data.summary.total }}</span></div>
                <div class="page-metric__label">Tables you can use</div>
              </div>
              <div class="page-metric">
                <div class="page-metric__value">{{ data.summary.pending_requests }}</div>
                <div class="page-metric__label">Requests waiting</div>
              </div>
            </div>
          </section>

          <div v-if="!data.identity.can_request" class="notice notice--warning">{{ cannotRequestText }}</div>

          <div class="page-tabs" role="tablist">
            <button class="page-tab" :class="{ 'is-active': tab === 'tables' }" role="tab" @click="tab = 'tables'">Tables</button>
            <button class="page-tab" :class="{ 'is-active': tab === 'requests' }" role="tab" @click="tab = 'requests'">
              My requests<span v-if="pendingCount" class="ma-count">{{ pendingCount }}</span>
            </button>
          </div>

          <!-- Tables -->
          <template v-if="tab === 'tables'">
            <div class="ma-toolbar">
              <input v-model="search" class="base-input ma-search" type="search" placeholder="orders" aria-label="Search tables" />
              <div class="ma-seg" role="radiogroup" aria-label="Show">
                <button :class="{ on: filter === 'all' }" @click="filter = 'all'">All <span>{{ counts.all }}</span></button>
                <button :class="{ on: filter === 'accessible' }" @click="filter = 'accessible'">Can access <span>{{ counts.accessible }}</span></button>
                <button :class="{ on: filter === 'none' }" @click="filter = 'none'">No access <span>{{ counts.none }}</span></button>
              </div>
              <select v-if="schemas.length > 1" v-model="schemaFilter" class="base-select" aria-label="Schema">
                <option value="">All schemas</option>
                <option v-for="s in schemas" :key="s" :value="s">{{ s }}</option>
              </select>
              <div class="ma-legend">
                <span><i class="pill pill--yes">R</i> can</span>
                <span><i class="pill pill--pending">R</i> requested</span>
                <span><i class="pill">R</i> can't</span>
              </div>
            </div>

            <EmptyState v-if="!data.tables.length" icon="table" title="No tables in this database" :text="`${data.database} has no tables or views yet.`" compact />
            <EmptyState v-else-if="!filtered.length" icon="search" title="Nothing matches" text="Try another name or show all tables." compact />

            <div v-else class="page-panel ma-table-wrap">
              <table class="ma-table">
                <thead>
                  <tr>
                    <th v-if="data.identity.can_request" class="ma-cb">
                      <input type="checkbox" :checked="allVisibleChecked" :disabled="!selectable.length" aria-label="Select all shown tables you can request" @change="toggleAllVisible" />
                    </th>
                    <th>Table</th>
                    <th class="ma-num">Rows</th>
                    <th class="ma-privs-h">
                      <span v-for="p in PRIVS" :key="p.key" :title="`${p.letter} = ${p.label} (${p.key})`">{{ p.letter }}</span>
                    </th>
                    <th>Access comes from</th>
                    <th v-if="data.identity.can_request"></th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="t in visible" :key="key(t)" :class="{ 'is-none': !hasAny(t), 'is-picked': rowChecked(t) }">
                    <td v-if="data.identity.can_request" class="ma-cb">
                      <input type="checkbox" :checked="rowChecked(t)" :disabled="!missing(t).length" :aria-label="`Request access to ${t.name}`" @change="toggleRow(t)" />
                    </td>
                    <td>
                      <div class="ma-name">
                        <span class="mono"><span v-if="showSchema" class="ma-schema">{{ t.schema }}.</span>{{ t.name }}</span>
                        <span v-if="kindLabel[t.kind]" class="badge badge--default">{{ kindLabel[t.kind] }}</span>
                      </div>
                      <div v-if="t.comment" class="ma-comment">{{ t.comment }}</div>
                    </td>
                    <td class="ma-num">{{ fmtRows(t.rows) }}</td>
                    <td>
                      <div class="ma-pills">
                        <button
                          v-for="p in PRIVS"
                          :key="p.key"
                          type="button"
                          class="pill"
                          :class="{
                            'pill--yes': hasPriv(t, p.key),
                            'pill--pending': !hasPriv(t, p.key) && isPending(t, p.key),
                            'pill--cart': inCart(t, p.key),
                            'pill--blocked': !hasPriv(t, p.key) && t.privileges[p.key]?.has && !t.schema_usage,
                          }"
                          :disabled="!data.identity.can_request || hasPriv(t, p.key) || isPending(t, p.key)"
                          :title="pillTitle(t, p)"
                          :aria-label="pillTitle(t, p)"
                          @click="toggleCart(t, p.key)"
                        >{{ p.letter }}</button>
                      </div>
                    </td>
                    <td class="ma-src">{{ sourceLine(t) }}</td>
                    <td v-if="data.identity.can_request" class="ma-act">
                      <button v-if="missing(t).length && !rowChecked(t)" class="base-btn base-btn--ghost base-btn--xs" @click="toggleRow(t)">Request</button>
                    </td>
                  </tr>
                </tbody>
              </table>
              <div v-if="filtered.length > visible.length" class="ma-more">
                <button class="base-btn base-btn--ghost base-btn--sm" @click="limit += 300">Show more ({{ filtered.length - visible.length }} left)</button>
              </div>
            </div>
          </template>

          <!-- My requests -->
          <template v-else>
            <EmptyState
              v-if="!loadingRequests && !requests.length"
              icon="inbox"
              title="No requests yet"
              text="Pick the tables you need on the Tables tab and send a request; it shows up here with its status."
              compact
            />
            <div v-else class="ma-reqs">
              <article v-for="r in requests" :key="r.id" class="page-panel ma-req">
                <header class="ma-req__head">
                  <span class="ma-req__id">#{{ r.id }}</span>
                  <span class="badge" :class="STATUS_BADGE[r.status]">{{ STATUS_LABEL[r.status] }}</span>
                  <span class="ma-muted">{{ r.database }} · {{ timeAgo(r.created_at) }}</span>
                  <span class="ma-spacer" />
                  <button
                    v-if="r.status === 'pending' || r.status === 'in_approval'"
                    class="base-btn base-btn--ghost base-btn--xs"
                    title="Copy a link that opens this request for review"
                    @click="copyRequestLink(r)"
                  >Copy link</button>
                  <button v-if="r.status === 'pending'" class="base-btn base-btn--danger base-btn--xs" @click="cancelRequest(r)">Cancel request</button>
                </header>
                <ul class="ma-req__items">
                  <li v-for="it in r.items" :key="it.id">
                    <span class="mono">{{ it.schema }}.{{ it.table }}</span>
                    <span class="ma-letters" title="Requested">{{ itemLetters(it.privileges) }}</span>
                    <span v-if="['granted', 'in_approval'].includes(r.status) && it.granted_privileges.length !== it.privileges.length" class="ma-muted">
                      → {{ it.granted_privileges.length ? itemLetters(it.granted_privileges) + ' approved' : 'not approved' }}
                    </span>
                  </li>
                </ul>
                <p class="ma-req__reason">“{{ r.reason }}”</p>
                <p v-if="r.decided_by" class="ma-req__decision">
                  {{ r.status === 'rejected' ? 'Declined' : 'Reviewed' }} by {{ r.decided_by }}<template v-if="r.granted_to && r.granted_to !== r.grantee"> · granted to role <span class="mono">{{ r.granted_to }}</span></template><template v-if="r.decision_note">: {{ r.decision_note }}</template>
                </p>
                <p v-if="r.error" class="ma-req__error">{{ r.error }}</p>
              </article>
            </div>
          </template>
        </template>
      </div>
    </div>

    <!-- Cart bar -->
    <div v-if="tab === 'tables' && cartList.length && !drawerOpen" class="ma-cart" role="region" aria-label="Request">
      <span><strong>{{ cartSummary.n }}</strong> table{{ cartSummary.n === 1 ? '' : 's' }}</span>
      <span class="ma-muted">
        <template v-for="(p, i) in cartSummary.per" :key="p.letter">{{ i ? ' · ' : '' }}{{ p.letter }} × {{ p.count }}</template>
      </span>
      <button class="base-btn base-btn--ghost base-btn--sm" @click="cart = {}">Clear</button>
      <button class="base-btn base-btn--primary base-btn--sm" @click="openDrawer">Review request</button>
    </div>

    <!-- Request drawer -->
    <div v-if="drawerOpen" class="modal-backdrop ma-drawer-bg" @click.self="drawerOpen = false" @keydown.esc="drawerOpen = false">
      <aside class="ma-drawer" role="dialog" aria-modal="true" aria-labelledby="ma-drawer-title">
        <header class="ma-drawer__head">
          <div>
            <div id="ma-drawer-title" class="ma-drawer__title">Request table access</div>
            <div class="ma-muted">For <span class="mono">{{ data?.identity.db_user }}</span> on {{ data?.database }}. An admin reviews it before anything changes.</div>
          </div>
          <button class="icon-btn" aria-label="Close" @click="drawerOpen = false">✕</button>
        </header>

        <div class="ma-drawer__body">
          <div class="ma-drawer__presets">
            <span class="ma-muted">Set all to</span>
            <button class="base-btn base-btn--ghost base-btn--xs" @click="applyPreset('read')">Read only</button>
            <button class="base-btn base-btn--ghost base-btn--xs" @click="applyPreset('write')">Read &amp; write</button>
          </div>
          <ul class="ma-drawer__list">
            <li v-for="c in cartList" :key="`${c.schema}.${c.table}`">
              <span class="mono ma-drawer__t">{{ c.schema }}.{{ c.table }}</span>
              <span class="ma-pills">
                <button
                  v-for="p in PRIVS"
                  :key="p.key"
                  type="button"
                  class="pill"
                  :class="{
                    'pill--yes': tableByKey.get(`${c.schema}.${c.table}`) && hasPriv(tableByKey.get(`${c.schema}.${c.table}`)!, p.key),
                    'pill--cart': c.privs.includes(p.key),
                  }"
                  :disabled="!!tableByKey.get(`${c.schema}.${c.table}`) && (hasPriv(tableByKey.get(`${c.schema}.${c.table}`)!, p.key) || isPending(tableByKey.get(`${c.schema}.${c.table}`)!, p.key))"
                  :title="`${p.label} (${p.key})`"
                  @click="drawerToggle(`${c.schema}.${c.table}`, p.key)"
                >{{ p.letter }}</button>
              </span>
            </li>
          </ul>

          <label class="form-label" for="ma-reason">Why do you need it?</label>
          <textarea id="ma-reason" v-model="reason" class="base-textarea" rows="3" placeholder="Building the monthly revenue report (JIRA-123)" />
          <div class="form-hint" :class="{ 'ma-warn': reason.length > 0 && !reasonOk }">At least 10 characters. The reviewer sees this.</div>
        </div>

        <footer class="ma-drawer__foot">
          <button class="base-btn base-btn--ghost base-btn--sm" @click="drawerOpen = false">Keep picking</button>
          <button class="base-btn base-btn--primary base-btn--sm" :disabled="!reasonOk || sending || !cartList.length" @click="sendRequest">
            {{ sending ? 'Sending…' : `Send request (${cartList.length} table${cartList.length === 1 ? '' : 's'})` }}
          </button>
        </footer>
      </aside>
    </div>
  </div>
</template>

<style scoped>
.ma { position: relative; }
.mono { font-family: var(--mono); }
.ma-muted { color: var(--muted); font-size: 12.5px; }
.ma-spacer { flex: 1; }
.ma-db { width: auto; min-width: 140px; }
.ma-loading { padding: 48px; text-align: center; color: var(--muted); }

.ma-id { display: flex; gap: 24px; align-items: center; justify-content: space-between; padding: 16px 18px; flex-wrap: wrap; }
.ma-id__main { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.ma-id__label { color: var(--muted); font-size: 12.5px; }
.ma-id__login { display: flex; align-items: center; gap: 8px; font-size: 15px; font-weight: 600; flex-wrap: wrap; }
.ma-id__roles { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.ma-id__metrics { flex-shrink: 0; }
.ma-of { color: var(--muted); font-weight: 400; font-size: 13px; }
.ma-chip { font-family: var(--mono); font-size: 12px; padding: 2px 8px; border-radius: 6px; background: var(--surface-2); border: 1px solid var(--border); }
.ma-count { margin-left: 6px; font-size: 11.5px; padding: 0 6px; border-radius: 6px; background: var(--warning-bg); color: var(--warning); }

.ma-toolbar { display: flex; gap: 10px; align-items: center; flex-wrap: wrap; }
.ma-search { width: 220px; }
.ma-seg { display: inline-flex; border: 1px solid var(--border-2); border-radius: 8px; overflow: hidden; }
.ma-seg button { border: 0; background: transparent; color: var(--text-2); font: inherit; font-size: 13px; padding: 6px 12px; cursor: pointer; }
.ma-seg button + button { border-left: 1px solid var(--border-2); }
.ma-seg button span { color: var(--muted); font-variant-numeric: tabular-nums; margin-left: 4px; }
.ma-seg button.on { background: var(--accent-bg); color: var(--accent); }
.ma-legend { margin-left: auto; display: flex; gap: 12px; color: var(--muted); font-size: 12px; }
.ma-legend span { display: inline-flex; gap: 4px; align-items: center; }
.ma-legend .pill { cursor: default; }

.ma-table-wrap { overflow: auto; }
.ma-table { width: 100%; border-collapse: collapse; font-size: 13px; }
.ma-table th { position: sticky; top: 0; background: var(--surface-2); text-align: left; font-weight: 500; font-size: 12px; color: var(--text-2); padding: 8px 10px; border-bottom: 1px solid var(--border); z-index: 1; }
.ma-table td { padding: 8px 10px; border-bottom: 1px solid var(--border); vertical-align: middle; }
.ma-table tr:hover td { background: var(--hover); }
.ma-table tr.is-picked td { background: var(--accent-bg); }
.ma-table tr.is-none .ma-name { color: var(--text-2); }
.ma-cb { width: 32px; }
.ma-num { text-align: right; font-variant-numeric: tabular-nums; color: var(--muted); white-space: nowrap; }
.ma-name { display: flex; align-items: center; gap: 6px; }
.ma-schema { color: var(--muted); font-family: var(--mono); }
.ma-comment { color: var(--muted); font-size: 12px; margin-top: 2px; max-width: 420px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ma-privs-h { white-space: nowrap; }
.ma-privs-h span { display: inline-block; width: 26px; text-align: center; margin-right: 4px; }
.ma-src { color: var(--muted); font-size: 12.5px; max-width: 260px; }
.ma-act { text-align: right; width: 90px; }
.ma-more { padding: 12px; text-align: center; }

.ma-pills { display: inline-flex; gap: 4px; }
.pill {
  width: 26px; height: 24px; border-radius: 6px; display: inline-flex; align-items: center; justify-content: center;
  font: 600 12px var(--mono); border: 1px dashed var(--border-2); color: var(--muted); background: transparent; cursor: pointer; font-style: normal;
}
.pill:disabled { cursor: default; }
.pill:not(:disabled):hover { border-color: var(--accent); color: var(--accent); }
.pill--yes { border: 1px solid transparent; background: var(--success-bg); color: var(--success); }
.pill--pending { border: 1px solid transparent; background: var(--warning-bg); color: var(--warning); }
.pill--blocked { border-style: solid; border-color: var(--warning); color: var(--warning); }
.pill--cart { border: 1px solid var(--accent); background: var(--accent-bg); color: var(--accent); }

.ma-reqs { display: flex; flex-direction: column; gap: 10px; }
.ma-req { padding: 14px 16px; display: flex; flex-direction: column; gap: 8px; }
.ma-req__head { display: flex; align-items: center; gap: 10px; }
.ma-req__id { font-weight: 600; font-variant-numeric: tabular-nums; }
.ma-req__items { list-style: none; margin: 0; padding: 0; display: flex; flex-wrap: wrap; gap: 6px 16px; font-size: 13px; }
.ma-req__items li { display: inline-flex; gap: 8px; align-items: center; }
.ma-letters { font: 600 12px var(--mono); color: var(--text-2); }
.ma-req__reason { margin: 0; color: var(--text-2); font-size: 13px; }
.ma-req__decision { margin: 0; font-size: 12.5px; color: var(--muted); }
.ma-req__error { margin: 0; font-size: 12.5px; color: var(--danger); }

.ma-cart {
  position: absolute; left: 50%; bottom: 20px; transform: translateX(-50%);
  display: flex; align-items: center; gap: 12px; padding: 10px 12px 10px 16px;
  background: var(--surface); border: 1px solid var(--border-2); border-radius: 12px; box-shadow: var(--shadow-md); z-index: 20; white-space: nowrap;
}

.ma-drawer-bg { justify-content: flex-end; padding: 0; }
.ma-drawer { width: min(460px, 100vw); height: 100%; background: var(--surface); border-left: 1px solid var(--border-2); box-shadow: var(--shadow-lg); display: flex; flex-direction: column; }
.ma-drawer__head { display: flex; justify-content: space-between; gap: 12px; padding: 18px 20px 12px; border-bottom: 1px solid var(--border); }
.ma-drawer__title { font-size: 16px; font-weight: 600; margin-bottom: 4px; }
.ma-drawer__body { flex: 1; overflow: auto; padding: 14px 20px; display: flex; flex-direction: column; gap: 10px; }
.ma-drawer__presets { display: flex; gap: 6px; align-items: center; }
.ma-drawer__list { list-style: none; margin: 0 0 8px; padding: 0; border: 1px solid var(--border); border-radius: 8px; }
.ma-drawer__list li { display: flex; justify-content: space-between; align-items: center; gap: 10px; padding: 8px 10px; }
.ma-drawer__list li + li { border-top: 1px solid var(--border); }
.ma-drawer__t { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13px; }
.ma-drawer__foot { display: flex; justify-content: flex-end; gap: 8px; padding: 12px 20px; border-top: 1px solid var(--border); }
.ma-warn { color: var(--warning); }

@media (max-width: 720px) {
  .ma-legend { display: none; }
  .ma-src { display: none; }
  .ma-search { width: 100%; }
}
</style>
