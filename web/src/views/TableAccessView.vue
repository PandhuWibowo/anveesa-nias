<script setup lang="ts">
// Table access (admin) — who can read or change which table, per connection.
// Inbox: access requests and tables added by migrations that nobody can use yet.
// Matrix: tables × users/roles; changes are staged in a tray, previewed as SQL,
// then applied or sent to an approval workflow. See docs/09-table-access.md.
import { ref, computed, watch, onMounted, nextTick } from 'vue'
import { useRoute } from 'vue-router'
import axios from 'axios'
import { useConnections } from '@/composables/useConnections'
import { useToast } from '@/composables/useToast'
import { readableError } from '@/utils/httpError'
import ConnectionGate from '@/components/ui/ConnectionGate.vue'
import EmptyState from '@/components/ui/EmptyState.vue'
import {
  PRIVS, STATUS_LABEL, STATUS_BADGE, tableAccessApi, effectiveFor, describeSources, timeAgo,
  type Matrix, type MatrixTable, type Principal, type Priv, type PrivState, type Inbox,
  type AccessRequest, type Change, type PlanResult,
} from '@/composables/useTableAccess'

const props = defineProps<{ activeConnId: number | null }>()
const emit = defineEmits<{ (e: 'set-conn', id: number): void }>()
const { connections } = useConnections()
const toast = useToast()

const SUPPORTED = ['postgres', 'mysql', 'mariadb']
const activeConn = computed(() => connections.value.find((c) => c.id === props.activeConnId) ?? null)
const isSupported = computed(() => !!activeConn.value && SUPPORTED.includes(activeConn.value.driver))

const tab = ref<'inbox' | 'matrix'>('inbox')
const database = ref('')
const matrix = ref<Matrix | null>(null)
const inbox = ref<Inbox | null>(null)
const loading = ref(false)
const loadError = ref('')
const forbidden = ref(false)
const scanNote = ref('')

const canManage = computed(() => !!matrix.value?.can_manage)

// ── Loading ───────────────────────────────────────────────────────

async function loadMatrix() {
  if (!props.activeConnId) return
  matrix.value = await tableAccessApi.matrix(props.activeConnId, database.value || undefined)
  database.value = matrix.value.database
}

async function loadInbox() {
  if (!props.activeConnId) return
  inbox.value = await tableAccessApi.inbox(props.activeConnId)
  initRequestState()
}

async function scan(quiet = true) {
  if (!props.activeConnId || !database.value) return
  try {
    const res = await tableAccessApi.scan(props.activeConnId, database.value)
    scanNote.value = res.baseline
      ? `Now watching ${database.value} for new tables. Tables created from now on show up here.`
      : ''
    if (!quiet) toast.info(res.found.length ? `${res.found.length} new table(s) found` : 'No new tables since the last check')
  } catch (e) {
    if (!quiet) toast.error(readableError(e, { action: 'Look for new tables' }))
  }
}

async function loadAll(opts: { scan?: boolean } = {}) {
  if (!props.activeConnId || !isSupported.value) return
  loading.value = true
  loadError.value = ''
  try {
    await loadMatrix()
    if (opts.scan) await scan()
    await loadInbox()
    forbidden.value = false
  } catch (e) {
    if (axios.isAxiosError(e) && e.response?.status === 403) forbidden.value = true
    else loadError.value = readableError(e, { action: 'Load table access', fallback: 'Could not read access from the database' })
  } finally {
    loading.value = false
  }
}

watch(() => props.activeConnId, () => {
  database.value = ''
  staged.value = {}
  selection.value = new Set()
  loadAll({ scan: true })
})
// ?conn=ID (from the Approvals inbox) switches to that connection first.
// ?request=RID (the "Copy link" on My access) opens the inbox on that request.
const route = useRoute()
const focusRequestId = ref<number | null>(Number(route.query.request) || null)
const highlightedRequest = ref<number | null>(null)
watch(inbox, async (ib) => {
  const id = focusRequestId.value
  if (!ib || !id) return
  focusRequestId.value = null
  const r = [...ib.requests, ...(ib.recent ?? [])].find((x) => x.id === id)
  if (!r) {
    toast.info(`Request #${id} is not open on this connection any more`)
    return
  }
  tab.value = 'inbox'
  // Show "Has now" against the request's own database.
  if (r.database && r.database !== database.value) {
    database.value = r.database
    try { await loadMatrix() } catch { /* the inbox still shows the request */ }
  }
  highlightedRequest.value = id
  await nextTick()
  document.getElementById(`ta-req-${id}`)?.scrollIntoView({ behavior: 'smooth', block: 'center' })
  window.setTimeout(() => { if (highlightedRequest.value === id) highlightedRequest.value = null }, 4000)
})
onMounted(() => {
  const conn = Number(route.query.conn)
  if (conn && conn !== props.activeConnId) {
    emit('set-conn', conn)
    return // the activeConnId watcher loads the page
  }
  loadAll({ scan: true })
})
// The connection list may still be loading on first visit.
watch(isSupported, (ok) => { if (ok && !matrix.value && !loading.value) loadAll({ scan: true }) })

async function changeDatabase() {
  staged.value = {}
  selection.value = new Set()
  await loadAll({ scan: true })
}

// ── Helpers ───────────────────────────────────────────────────────

const tkey = (t: { schema: string; name?: string; table?: string }) => `${t.schema}.${t.name ?? t.table}`
const ckey = (pk: string, tk: string) => `${pk}|${tk}`

const principalByKey = computed(() => new Map((matrix.value?.principals ?? []).map((p) => [p.key, p])))
const tableByKey = computed(() => new Map((matrix.value?.tables ?? []).map((t) => [tkey(t), t])))

function eff(p: Principal, t: MatrixTable): Record<Priv, PrivState> {
  return effectiveFor(matrix.value!, p, t)
}

function letters(privs: Priv[]) {
  return PRIVS.filter((x) => privs.includes(x.key)).map((x) => x.letter).join(' ')
}

const pendingCells = computed(() => {
  const out = new Map<string, Set<Priv>>()
  for (const c of matrix.value?.pending ?? []) {
    const k = ckey(c.principal, `${c.schema}.${c.table}`)
    const s = out.get(k) ?? new Set<Priv>()
    c.privileges.forEach((p) => s.add(p))
    out.set(k, s)
  }
  return out
})

// ── Staged changes (the tray) ─────────────────────────────────────

type Staged = { principal: string; schema: string; table: string; grant: Priv[]; revoke: Priv[] }
const staged = ref<Record<string, Staged>>({})
const stagedList = computed(() => Object.values(staged.value).filter((s) => s.grant.length || s.revoke.length))

function stage(pk: string, t: { schema: string; name: string }, priv: Priv, action: 'grant' | 'revoke' | 'clear') {
  const k = ckey(pk, tkey(t))
  const cur = staged.value[k] ?? { principal: pk, schema: t.schema, table: t.name, grant: [], revoke: [] }
  const next: Staged = { ...cur, grant: cur.grant.filter((x) => x !== priv), revoke: cur.revoke.filter((x) => x !== priv) }
  if (action === 'grant') next.grant.push(priv)
  if (action === 'revoke') next.revoke.push(priv)
  const all = { ...staged.value }
  if (next.grant.length || next.revoke.length) all[k] = next
  else delete all[k]
  staged.value = all
}

function stagedState(pk: string, tk: string, priv: Priv): 'grant' | 'revoke' | null {
  const s = staged.value[ckey(pk, tk)]
  if (!s) return null
  if (s.grant.includes(priv)) return 'grant'
  if (s.revoke.includes(priv)) return 'revoke'
  return null
}

function isDirect(p: Principal, t: MatrixTable, priv: Priv) {
  return (t.grants[p.key] ?? []).includes(priv)
}

function readOnlyCell(p: Principal, t: MatrixTable) {
  return (p.is_superuser && matrix.value?.driver === 'postgres') || (!!t.owner && t.owner === p.key)
}

function toggleLetter(p: Principal, t: MatrixTable, priv: Priv) {
  if (!canManage.value || readOnlyCell(p, t)) return
  const st = stagedState(p.key, tkey(t), priv)
  if (st) return stage(p.key, t, priv, 'clear')
  stage(p.key, t, priv, isDirect(p, t, priv) ? 'revoke' : 'grant')
}

/** Apply one action to many cells. preset: list of privileges to end up with (others revoked). */
function applyToCells(cells: { p: Principal; t: MatrixTable }[], op: { grant?: Priv[]; revoke?: Priv[]; exact?: Priv[] }) {
  let n = 0
  for (const { p, t } of cells) {
    if (readOnlyCell(p, t)) continue
    const e = eff(p, t)
    for (const { key: priv } of PRIVS) {
      const direct = isDirect(p, t, priv)
      let want: 'grant' | 'revoke' | 'clear' | null = null
      if (op.exact) want = op.exact.includes(priv) ? (e[priv].has ? 'clear' : 'grant') : direct ? 'revoke' : 'clear'
      else if (op.grant?.includes(priv)) want = e[priv].has && !stagedState(p.key, tkey(t), priv) ? null : 'grant'
      else if (op.revoke?.includes(priv)) want = direct ? 'revoke' : null
      if (want === 'grant' && direct) want = 'clear'
      if (want) {
        stage(p.key, t, priv, want)
        if (want !== 'clear') n++
      }
    }
  }
  return n
}

function describeStaged(s: Staged) {
  const parts: string[] = []
  if (s.grant.length) parts.push(`+${letters(s.grant)}`)
  if (s.revoke.length) parts.push(`−${letters(s.revoke)}`)
  return parts.join('  ')
}

function unstage(s: Staged) {
  const all = { ...staged.value }
  delete all[ckey(s.principal, `${s.schema}.${s.table}`)]
  staged.value = all
}

const trayOpen = ref(false)
const preview = ref<PlanResult | null>(null)
const previewing = ref(false)
const applying = ref(false)

const changes = computed<Change[]>(() => stagedList.value.map((s) => ({ principal: s.principal, schema: s.schema, table: s.table, grant: s.grant, revoke: s.revoke })))

async function previewPlan() {
  if (!props.activeConnId || !changes.value.length) return
  previewing.value = true
  try {
    preview.value = await tableAccessApi.plan(props.activeConnId, { database: database.value, changes: changes.value, mode: 'preview' })
  } catch (e) {
    toast.error(readableError(e, { action: 'Preview changes' }))
  } finally {
    previewing.value = false
  }
}

async function runPlan(mode: 'apply' | 'request') {
  if (!props.activeConnId) return
  applying.value = true
  try {
    const res = await tableAccessApi.plan(props.activeConnId, {
      database: database.value,
      changes: changes.value,
      mode,
      workflow_id: preview.value?.workflows?.[0]?.id,
    })
    if (res.status === 'requested') toast.success(`Sent to the approval workflow (${res.requests?.length ?? 1} request)`)
    else if (res.status === 'unchanged') toast.info('Nothing to change — the database already matches')
    else toast.success(`Applied ${res.items?.length ?? 0} change(s)`)
    if (res.warnings?.length) toast.info(res.warnings.join(' · '))
    staged.value = {}
    preview.value = null
    trayOpen.value = false
    await Promise.all([loadMatrix(), loadInbox()])
  } catch (e) {
    if (axios.isAxiosError(e) && e.response?.status === 409) {
      preview.value = { ...(preview.value ?? { batches: [], items: [], warnings: [] }), approval_required: true, workflows: e.response.data?.workflows ?? [] }
      toast.info('An approval workflow applies to this connection — send the changes there instead')
    } else toast.error(readableError(e, { action: 'Apply changes' }))
  } finally {
    applying.value = false
  }
}

watch(stagedList, () => { preview.value = null })

// ── Matrix view ───────────────────────────────────────────────────

const tableSearch = ref('')
const principalSearch = ref('')
const principalKind = ref<'all' | 'roles' | 'users'>('all')
const schemaFilter = ref('')
const onlyUngranted = ref(false)
const rowLimit = ref(120)

const schemas = computed(() => [...new Set((matrix.value?.tables ?? []).map((t) => t.schema))])

function hasOthersGrants(t: MatrixTable) {
  return Object.entries(t.grants).some(([k, v]) => k !== 'PUBLIC' && k !== t.owner && v.length > 0)
}

const visiblePrincipals = computed(() => {
  const q = principalSearch.value.trim().toLowerCase()
  const list = (matrix.value?.principals ?? []).filter((p) => {
    if (principalKind.value === 'roles' && !p.is_role) return false
    if (principalKind.value === 'users' && p.is_role) return false
    if (q && !p.key.toLowerCase().includes(q) && !(p.nias_users ?? []).some((u) => u.toLowerCase().includes(q))) return false
    return true
  })
  // Roles first (granting to a role covers every member), then users.
  return [...list].sort((a, b) => Number(b.is_role) - Number(a.is_role) || a.key.localeCompare(b.key))
})

const filteredTables = computed(() => {
  const q = tableSearch.value.trim().toLowerCase()
  return (matrix.value?.tables ?? []).filter((t) => {
    if (schemaFilter.value && t.schema !== schemaFilter.value) return false
    if (onlyUngranted.value && hasOthersGrants(t)) return false
    if (q && !tkey(t).toLowerCase().includes(q)) return false
    return true
  })
})
const visibleTables = computed(() => filteredTables.value.slice(0, rowLimit.value))
watch([tableSearch, schemaFilter, onlyUngranted], () => { rowLimit.value = 120 })

// Effective privileges for the visible slice only.
const effCache = computed(() => {
  const m = new Map<string, Record<Priv, PrivState>>()
  if (!matrix.value) return m
  for (const t of visibleTables.value) for (const p of visiblePrincipals.value) m.set(ckey(p.key, tkey(t)), effectiveFor(matrix.value, p, t))
  return m
})

function letterClass(p: Principal, t: MatrixTable, priv: Priv) {
  const tk = tkey(t)
  const st = stagedState(p.key, tk, priv)
  if (st === 'grant') return 'l-add'
  if (st === 'revoke') return 'l-del'
  if (isDirect(p, t, priv)) return 'l-direct'
  if (effCache.value.get(ckey(p.key, tk))?.[priv]?.has) return 'l-inherit'
  if (pendingCells.value.get(ckey(p.key, tk))?.has(priv)) return 'l-pending'
  return ''
}

function letterTitle(p: Principal, t: MatrixTable, priv: Priv) {
  const label = PRIVS.find((x) => x.key === priv)!.label
  const tk = tkey(t)
  const st = stagedState(p.key, tk, priv)
  if (st) return `${label}: will be ${st === 'grant' ? 'granted' : 'revoked'} — click to undo`
  const e = effCache.value.get(ckey(p.key, tk))?.[priv]
  let text = `${p.key} · ${tk} · ${label}: ${e?.has ? describeSources(e) : 'no access'}`
  if (pendingCells.value.get(ckey(p.key, tk))?.has(priv)) text += ' · requested'
  if (canManage.value && !readOnlyCell(p, t)) text += isDirect(p, t, priv) ? ' — click to revoke' : ' — click to grant'
  return text
}

// Selection
const selection = ref<Set<string>>(new Set())
const anchor = ref<{ r: number; c: number } | null>(null)

function selectCell(ri: number, ci: number, ev: MouseEvent) {
  if (!canManage.value) return
  const t = visibleTables.value[ri]
  const p = visiblePrincipals.value[ci]
  const k = ckey(p.key, tkey(t))
  const next = new Set(ev.metaKey || ev.ctrlKey || ev.shiftKey ? selection.value : [])
  if (ev.shiftKey && anchor.value) {
    const [r0, r1] = [Math.min(anchor.value.r, ri), Math.max(anchor.value.r, ri)]
    const [c0, c1] = [Math.min(anchor.value.c, ci), Math.max(anchor.value.c, ci)]
    for (let r = r0; r <= r1; r++) for (let c = c0; c <= c1; c++) next.add(ckey(visiblePrincipals.value[c].key, tkey(visibleTables.value[r])))
  } else {
    if (next.has(k) && (ev.metaKey || ev.ctrlKey)) next.delete(k)
    else next.add(k)
    anchor.value = { r: ri, c: ci }
  }
  selection.value = next
}

function selectRow(t: MatrixTable) {
  if (!canManage.value) return
  selection.value = new Set(visiblePrincipals.value.map((p) => ckey(p.key, tkey(t))))
}
function selectColumn(p: Principal) {
  if (!canManage.value) return
  selection.value = new Set(filteredTables.value.map((t) => ckey(p.key, tkey(t))))
}

const selectedCells = computed(() => {
  const out: { p: Principal; t: MatrixTable }[] = []
  for (const k of selection.value) {
    const i = k.indexOf('|')
    const p = principalByKey.value.get(k.slice(0, i))
    const t = tableByKey.value.get(k.slice(i + 1))
    if (p && t) out.push({ p, t })
  }
  return out
})

function bulk(op: { grant?: Priv[]; revoke?: Priv[]; exact?: Priv[] }) {
  const n = applyToCells(selectedCells.value, op)
  if (!n) toast.info('Nothing to change for the selected cells')
}

// ── Copy / grant helpers (used from the inbox and the matrix) ─────

const copyFrom = ref('')
const copyCandidates = computed(() => (matrix.value?.tables ?? []).filter(hasOthersGrants).map(tkey))

function copyAccess(fromKey: string, targets: { schema: string; name: string }[]) {
  const src = tableByKey.value.get(fromKey)
  if (!src || !matrix.value) return 0
  let n = 0
  for (const [pk, privs] of Object.entries(src.grants)) {
    if (pk === 'PUBLIC' || pk === src.owner) continue
    const p = principalByKey.value.get(pk)
    if (!p) continue
    for (const target of targets) {
      const t = tableByKey.value.get(tkey(target))
      if (!t || tkey(t) === fromKey) continue
      n += applyToCells([{ p, t }], { grant: privs })
    }
  }
  return n
}

// Grant dialog (pick principals + preset) for new tables.
const grantDialog = ref<{ targets: { schema: string; name: string }[]; principals: Set<string>; preset: 'read' | 'write'; search: string } | null>(null)
function openGrantDialog(targets: { schema: string; name: string }[]) {
  grantDialog.value = { targets, principals: new Set(), preset: 'read', search: '' }
}
const grantDialogPrincipals = computed(() => {
  const q = grantDialog.value?.search.trim().toLowerCase() ?? ''
  return [...(matrix.value?.principals ?? [])]
    .filter((p) => !p.is_superuser && (!q || p.key.toLowerCase().includes(q)))
    .sort((a, b) => Number(b.is_role) - Number(a.is_role) || a.key.localeCompare(b.key))
})
function confirmGrantDialog() {
  const d = grantDialog.value
  if (!d) return
  const privs: Priv[] = d.preset === 'read' ? ['SELECT'] : ['SELECT', 'INSERT', 'UPDATE', 'DELETE']
  const cells: { p: Principal; t: MatrixTable }[] = []
  for (const pk of d.principals) {
    const p = principalByKey.value.get(pk)
    for (const target of d.targets) {
      const t = tableByKey.value.get(tkey(target))
      if (p && t) cells.push({ p, t })
    }
  }
  const n = applyToCells(cells, { grant: privs })
  grantDialog.value = null
  afterStage(n)
}

function afterStage(n: number) {
  if (n) {
    toast.success(`${n} change(s) added to the tray — review and apply them`)
    trayOpen.value = true
  } else toast.info('Nothing to change: they already have this access')
}

// ── Inbox: new tables ─────────────────────────────────────────────

const newTables = computed(() => (inbox.value?.new_tables ?? []).filter((n) => n.database === database.value))
const otherDbNewTables = computed(() => (inbox.value?.new_tables ?? []).filter((n) => n.database !== database.value))
const pickedNew = ref<Set<number>>(new Set())
const pickedNewTables = computed(() => newTables.value.filter((n) => pickedNew.value.has(n.id)).map((n) => ({ schema: n.schema, name: n.table })))
watch(newTables, (list) => {
  pickedNew.value = new Set([...pickedNew.value].filter((id) => list.some((n) => n.id === id)))
})

function toggleNew(id: number) {
  const s = new Set(pickedNew.value)
  if (s.has(id)) s.delete(id)
  else s.add(id)
  pickedNew.value = s
}
function toggleAllNew() {
  pickedNew.value = pickedNew.value.size === newTables.value.length ? new Set() : new Set(newTables.value.map((n) => n.id))
}

function copyToPicked() {
  if (!copyFrom.value || !pickedNewTables.value.length) return
  afterStage(copyAccess(copyFrom.value, pickedNewTables.value))
}

// Suggest a reference table: the existing table whose name shares the longest prefix.
function suggestReference(name: string) {
  let best = ''
  let bestLen = 2
  for (const k of copyCandidates.value) {
    const other = k.split('.').pop()!
    let i = 0
    while (i < other.length && i < name.length && other[i] === name[i]) i++
    if (i > bestLen && other !== name) { best = k; bestLen = i }
  }
  return best
}

watch(pickedNewTables, (list) => {
  if (list.length && !copyFrom.value) copyFrom.value = suggestReference(list[0].name)
})

async function dismissPicked() {
  if (!props.activeConnId || !pickedNew.value.size) return
  try {
    await tableAccessApi.dismiss(props.activeConnId, [...pickedNew.value])
    toast.success(`${pickedNew.value.size} table(s) hidden from the inbox`)
    pickedNew.value = new Set()
    await loadInbox()
  } catch (e) {
    toast.error(readableError(e, { action: 'Dismiss tables' }))
  }
}

function openInMatrix(name: string) {
  tableSearch.value = name
  tab.value = 'matrix'
}

// ── Inbox: requests ───────────────────────────────────────────────

const reqItems = ref<Record<number, Record<number, Priv[]>>>({})
const reqGrantee = ref<Record<number, string>>({})
const declining = ref<Record<number, string | undefined>>({})
const deciding = ref<number | null>(null)

const pendingRequests = computed(() => (inbox.value?.requests ?? []).filter((r) => r.status === 'pending'))
const inApproval = computed(() => (inbox.value?.requests ?? []).filter((r) => r.status === 'in_approval'))

function initRequestState() {
  for (const r of inbox.value?.requests ?? []) {
    if (!reqItems.value[r.id]) reqItems.value[r.id] = Object.fromEntries(r.items.map((it) => [it.id, [...it.privileges]]))
    if (!reqGrantee.value[r.id]) reqGrantee.value[r.id] = r.grantee
  }
}

function toggleReqPriv(r: AccessRequest, itemId: number, priv: Priv) {
  const cur = reqItems.value[r.id][itemId] ?? []
  reqItems.value[r.id][itemId] = cur.includes(priv) ? cur.filter((x) => x !== priv) : [...cur, priv]
}

function selectedCount(r: AccessRequest) {
  return r.items.reduce((n, it) => n + (reqItems.value[r.id]?.[it.id]?.length ?? 0), 0)
}
function requestedCount(r: AccessRequest) {
  return r.items.reduce((n, it) => n + it.privileges.length, 0)
}

function currentLetters(r: AccessRequest, schema: string, table: string): Priv[] {
  const p = principalByKey.value.get(r.grantee)
  const t = tableByKey.value.get(`${schema}.${table}`)
  if (!p || !t || r.database !== database.value) return []
  const e = eff(p, t)
  return PRIVS.map((x) => x.key).filter((k) => e[k].has)
}

function granteeOptions(r: AccessRequest) {
  const p = principalByKey.value.get(r.grantee)
  return [r.grantee, ...(p?.member_of ?? [])]
}

/** "2 of 3 other members of analyst already have this" — a hint to grant to the role instead. */
function roleHint(r: AccessRequest) {
  const p = principalByKey.value.get(r.grantee)
  if (!p || !matrix.value || r.database !== database.value) return null
  let best: { role: string; have: number; total: number } | null = null
  for (const role of p.member_of) {
    const members = matrix.value.principals.filter((x) => !x.is_role && x.key !== p.key && x.inherits.includes(role))
    if (!members.length) continue
    const have = members.filter((m) =>
      r.items.every((it) => {
        const t = tableByKey.value.get(`${it.schema}.${it.table}`)
        if (!t) return false
        const e = eff(m, t)
        return it.privileges.every((pr) => e[pr].has)
      }),
    ).length
    if (have && (!best || have / members.length > best.have / best.total)) best = { role, have, total: members.length }
  }
  return best
}

async function decide(r: AccessRequest, action: 'approve' | 'reject', mode: 'apply' | 'request' = 'apply', workflowId?: number) {
  if (!props.activeConnId) return
  deciding.value = r.id
  try {
    const body =
      action === 'reject'
        ? { action, note: declining.value[r.id] ?? '' }
        : {
            action,
            mode,
            workflow_id: workflowId,
            grantee: reqGrantee.value[r.id] !== r.grantee ? reqGrantee.value[r.id] : undefined,
            items: r.items.map((it) => ({ id: it.id, privileges: reqItems.value[r.id]?.[it.id] ?? [] })),
          }
    const res = await tableAccessApi.decide(props.activeConnId, r.id, body)
    const msg: Record<string, string> = {
      rejected: `Request #${r.id} declined`,
      granted: `Request #${r.id} granted`,
      requested: `Request #${r.id} approved and sent to the approval workflow`,
      applied: `Request #${r.id} granted`,
    }
    toast.success(msg[res.status] ?? `Request #${r.id} updated`)
    delete declining.value[r.id]
    await Promise.all([loadInbox(), loadMatrix()])
  } catch (e) {
    if (axios.isAxiosError(e) && e.response?.status === 409 && e.response.data?.approval_required) {
      const wf = e.response.data.workflows?.[0]
      if (wf && window.confirm(`An approval workflow ("${wf.name}") applies to this connection. Send the grant there?`)) {
        deciding.value = null
        return decide(r, 'approve', 'request', wf.id)
      }
    } else toast.error(readableError(e, { action: action === 'approve' ? 'Approve request' : 'Decline request' }))
  } finally {
    deciding.value = null
  }
}

const inboxCount = computed(() => pendingRequests.value.length + newTables.value.length)
</script>

<template>
  <div class="page-shell ta">
    <div class="page-scroll">
      <div class="page-stack">
        <section class="page-hero">
          <div class="page-hero__content">
            <div class="page-title">Table access</div>
            <div class="page-subtitle">
              Who can read and change which table. Grant what people ask for, and give new tables from migrations to the right roles in one step.
              For users, passwords, schema-wide grants and other privileges, use <router-link :to="{ name: 'db-users' }">DB Users &amp; Grants</router-link>.
            </div>
          </div>
          <div v-if="isSupported && !forbidden" class="page-hero__actions">
            <select v-if="(matrix?.databases.length ?? 0) > 1" v-model="database" class="base-select ta-db" aria-label="Database" @change="changeDatabase">
              <option v-for="d in matrix?.databases" :key="d" :value="d">{{ d }}</option>
            </select>
            <button class="base-btn base-btn--ghost base-btn--sm" :disabled="loading" @click="scan(false).then(loadInbox)">Check for new tables</button>
            <button class="base-btn base-btn--ghost base-btn--sm" :disabled="loading" @click="loadAll()">Refresh</button>
          </div>
        </section>

        <ConnectionGate
          v-if="!isSupported"
          :drivers="['postgres', 'mysql', 'mariadb']"
          label="PostgreSQL or MySQL"
          short="database"
          purpose="to manage who can access its tables"
          icon="lock"
          @select="(id: number) => emit('set-conn', id)"
        />
        <EmptyState
          v-else-if="forbidden"
          icon="lock"
          title="You can't manage table access"
          text="This page needs the &quot;Manage Database Users & Grants&quot; or &quot;Review Table Access Requests&quot; permission. Ask an administrator to add it to your role."
        />
        <EmptyState v-else-if="loadError && !matrix" icon="lock" title="Couldn't read table access" :text="loadError" action-label="Try again" @action="loadAll()" />
        <div v-else-if="loading && !matrix" class="ta-loading">Reading users, roles and grants…</div>

        <template v-else-if="matrix">
          <div class="page-metrics">
            <div class="page-metric"><div class="page-metric__value">{{ pendingRequests.length }}</div><div class="page-metric__label">Requests to review</div></div>
            <div class="page-metric"><div class="page-metric__value">{{ newTables.length }}</div><div class="page-metric__label">New tables without access</div></div>
            <div class="page-metric"><div class="page-metric__value">{{ matrix.principals.filter((p) => p.is_role).length }} / {{ matrix.principals.filter((p) => !p.is_role).length }}</div><div class="page-metric__label">Roles / users</div></div>
            <div class="page-metric"><div class="page-metric__value">{{ matrix.tables.length }}</div><div class="page-metric__label">Tables in {{ matrix.database }}</div></div>
          </div>

          <div v-if="!canManage" class="notice notice--info">You can review requests. Changing grants directly needs "Manage Database Users &amp; Grants".</div>

          <div class="page-tabs" role="tablist">
            <button class="page-tab" :class="{ 'is-active': tab === 'inbox' }" role="tab" @click="tab = 'inbox'">
              Inbox<span v-if="inboxCount" class="ta-count">{{ inboxCount }}</span>
            </button>
            <button class="page-tab" :class="{ 'is-active': tab === 'matrix' }" role="tab" @click="tab = 'matrix'">Who has access</button>
          </div>

          <!-- ── Inbox ── -->
          <template v-if="tab === 'inbox'">
            <div v-if="scanNote" class="notice notice--info">{{ scanNote }}</div>

            <EmptyState
              v-if="!pendingRequests.length && !newTables.length && !inApproval.length"
              icon="check"
              title="Nothing needs you right now"
              :text="`No open requests and no new tables without access in ${matrix.database}. New tables are checked every 10 minutes.`"
              compact
            />

            <!-- Requests -->
            <section v-if="pendingRequests.length" class="ta-section">
              <h2 class="ta-h">Access requests <span>{{ pendingRequests.length }}</span></h2>
              <article v-for="r in pendingRequests" :id="`ta-req-${r.id}`" :key="r.id" class="page-panel ta-req" :class="{ 'is-focused': highlightedRequest === r.id }">
                <header class="ta-req__head">
                  <div>
                    <strong>{{ r.requester_name || 'Someone' }}</strong>
                    <span class="ta-muted"> asks for {{ r.items.length }} table{{ r.items.length === 1 ? '' : 's' }} as </span>
                    <span class="mono">{{ r.grantee }}</span>
                  </div>
                  <span class="ta-muted">#{{ r.id }} · {{ r.database }} · {{ timeAgo(r.created_at) }}</span>
                </header>
                <p class="ta-req__reason">“{{ r.reason }}”</p>

                <table class="ta-req__items">
                  <thead><tr><th>Table</th><th>Has now</th><th>Approve</th></tr></thead>
                  <tbody>
                    <tr v-for="it in r.items" :key="it.id">
                      <td class="mono">{{ it.schema }}.{{ it.table }}</td>
                      <td class="ta-muted mono">{{ letters(currentLetters(r, it.schema, it.table)) || '—' }}</td>
                      <td>
                        <span class="ta-pills">
                          <button
                            v-for="p in PRIVS.filter((x) => it.privileges.includes(x.key))"
                            :key="p.key"
                            type="button"
                            class="pill"
                            :class="{ 'pill--cart': reqItems[r.id]?.[it.id]?.includes(p.key) }"
                            :title="`${p.label} (${p.key}) — click to ${reqItems[r.id]?.[it.id]?.includes(p.key) ? 'leave out' : 'include'}`"
                            @click="toggleReqPriv(r, it.id, p.key)"
                          >{{ p.letter }}</button>
                        </span>
                      </td>
                    </tr>
                  </tbody>
                </table>

                <div v-if="roleHint(r)" class="ta-hint">
                  {{ roleHint(r)!.have }} of {{ roleHint(r)!.total }} other members of <span class="mono">{{ roleHint(r)!.role }}</span> already have this access.
                  <button v-if="reqGrantee[r.id] !== roleHint(r)!.role" class="ta-link" @click="reqGrantee[r.id] = roleHint(r)!.role">Grant to the role instead</button>
                </div>

                <footer class="ta-req__foot">
                  <label class="ta-grantee">
                    <span class="ta-muted">Grant to</span>
                    <select v-model="reqGrantee[r.id]" class="base-select">
                      <option v-for="g in granteeOptions(r)" :key="g" :value="g">{{ g === r.grantee ? `${g} (their login)` : `role ${g}` }}</option>
                    </select>
                  </label>
                  <span class="ta-spacer" />
                  <template v-if="declining[r.id] !== undefined">
                    <input v-model="declining[r.id]" class="base-input ta-decline" placeholder="Use the reporting replica instead" aria-label="Reason for declining" @keydown.enter="declining[r.id] && decide(r, 'reject')" />
                    <button class="base-btn base-btn--ghost base-btn--sm" @click="delete declining[r.id]">Back</button>
                    <button class="base-btn base-btn--danger base-btn--sm" :disabled="!declining[r.id]?.trim() || deciding === r.id" @click="decide(r, 'reject')">Decline</button>
                  </template>
                  <template v-else>
                    <button class="base-btn base-btn--danger base-btn--sm" @click="declining[r.id] = ''">Decline…</button>
                    <button class="base-btn base-btn--primary base-btn--sm" :disabled="!selectedCount(r) || deciding === r.id" @click="decide(r, 'approve')">
                      {{ deciding === r.id ? 'Granting…' : selectedCount(r) === requestedCount(r) ? 'Approve & grant' : `Approve ${selectedCount(r)} of ${requestedCount(r)}` }}
                    </button>
                  </template>
                </footer>
              </article>
            </section>

            <section v-if="inApproval.length" class="ta-section">
              <h2 class="ta-h">In the approval workflow <span>{{ inApproval.length }}</span></h2>
              <div class="page-panel ta-rows">
                <div v-for="r in inApproval" :id="`ta-req-${r.id}`" :key="r.id" class="ta-row" :class="{ 'is-focused': highlightedRequest === r.id }">
                  <span>#{{ r.id }} <strong>{{ r.requester_name }}</strong> → <span class="mono">{{ r.granted_to || r.grantee }}</span></span>
                  <span class="ta-muted">{{ r.items.map((i) => i.table).join(', ') }}</span>
                  <span class="ta-spacer" />
                  <router-link class="ta-link" :to="{ name: 'sql-requests' }">Open SQL requests</router-link>
                </div>
              </div>
            </section>

            <!-- New tables -->
            <section v-if="newTables.length" class="ta-section">
              <h2 class="ta-h">New tables without access <span>{{ newTables.length }}</span></h2>
              <p class="ta-muted ta-p">Created since Nias started watching {{ matrix.database }} (usually by a migration). Only their owner can use them until you grant access.</p>
              <div class="page-panel">
                <div class="ta-newbar">
                  <label class="ta-cbl"><input type="checkbox" :checked="pickedNew.size === newTables.length" @change="toggleAllNew" /> {{ pickedNew.size ? `${pickedNew.size} selected` : 'Select all' }}</label>
                  <template v-if="pickedNew.size && canManage">
                    <span class="ta-muted">Copy access from</span>
                    <select v-model="copyFrom" class="base-select ta-copy" aria-label="Reference table">
                      <option value="">Choose a table…</option>
                      <option v-for="k in copyCandidates" :key="k" :value="k">{{ k }}</option>
                    </select>
                    <button class="base-btn base-btn--primary base-btn--sm" :disabled="!copyFrom" @click="copyToPicked">Copy access</button>
                    <button class="base-btn base-btn--ghost base-btn--sm" @click="openGrantDialog(pickedNewTables)">Grant to…</button>
                    <button class="base-btn base-btn--ghost base-btn--sm" title="For tables nobody else needs, like jobs or cache" @click="dismissPicked">Not needed</button>
                  </template>
                </div>
                <div v-for="n in newTables" :key="n.id" class="ta-row" :class="{ 'is-picked': pickedNew.has(n.id) }">
                  <input type="checkbox" :checked="pickedNew.has(n.id)" :aria-label="`Select ${n.table}`" @change="toggleNew(n.id)" />
                  <span class="mono">{{ n.schema }}.{{ n.table }}</span>
                  <span class="ta-muted">first seen {{ timeAgo(n.first_seen_at) }}</span>
                  <span class="ta-spacer" />
                  <button class="ta-link" @click="openInMatrix(n.table)">See in matrix</button>
                </div>
              </div>
            </section>
            <p v-if="otherDbNewTables.length" class="ta-muted ta-p">
              {{ otherDbNewTables.length }} more new table(s) in other databases: {{ [...new Set(otherDbNewTables.map((n) => n.database))].join(', ') }}. Switch database above to handle them.
            </p>

            <section v-if="inbox?.recent?.length" class="ta-section">
              <h2 class="ta-h">Recently decided</h2>
              <div class="page-panel ta-rows">
                <div v-for="r in inbox.recent.slice(0, 10)" :id="`ta-req-${r.id}`" :key="r.id" class="ta-row" :class="{ 'is-focused': highlightedRequest === r.id }">
                  <span class="badge" :class="STATUS_BADGE[r.status]">{{ STATUS_LABEL[r.status] }}</span>
                  <span>#{{ r.id }} <strong>{{ r.requester_name }}</strong></span>
                  <span class="ta-muted ta-ellipsis">{{ r.items.map((i) => `${i.table} ${letters(i.granted_privileges.length ? i.granted_privileges : i.privileges)}`).join(', ') }}</span>
                  <span class="ta-spacer" />
                  <span class="ta-muted">{{ r.decided_by ? `by ${r.decided_by}` : '' }} {{ timeAgo(r.decided_at || r.updated_at) }}</span>
                </div>
              </div>
            </section>
          </template>

          <!-- ── Matrix ── -->
          <template v-else>
            <div class="ta-toolbar">
              <input v-model="tableSearch" type="search" class="base-input ta-search" placeholder="Filter tables" aria-label="Filter tables" />
              <input v-model="principalSearch" type="search" class="base-input ta-search" placeholder="Filter users and roles" aria-label="Filter users and roles" />
              <div class="ta-seg" role="radiogroup" aria-label="Show">
                <button :class="{ on: principalKind === 'all' }" @click="principalKind = 'all'">All</button>
                <button :class="{ on: principalKind === 'roles' }" @click="principalKind = 'roles'">Roles</button>
                <button :class="{ on: principalKind === 'users' }" @click="principalKind = 'users'">Users</button>
              </div>
              <select v-if="schemas.length > 1" v-model="schemaFilter" class="base-select" aria-label="Schema">
                <option value="">All schemas</option>
                <option v-for="s in schemas" :key="s" :value="s">{{ s }}</option>
              </select>
              <label class="ta-cbl"><input v-model="onlyUngranted" type="checkbox" /> Only tables nobody has been given</label>
            </div>
            <div class="ta-legend">
              <span><i class="lt l-direct">R</i> granted directly</span>
              <span><i class="lt l-inherit">R</i> through a role, PUBLIC or ownership</span>
              <span><i class="lt l-pending">R</i> requested</span>
              <span><i class="lt l-add">R</i> / <i class="lt l-del">R</i> staged</span>
              <span v-if="canManage" class="ta-muted">Click a letter to grant or revoke · click cells, a row or a column to change many at once (Shift for a range)</span>
            </div>

            <!-- Selection bar -->
            <div v-if="selection.size && canManage" class="ta-selbar">
              <strong>{{ selection.size }} cell{{ selection.size === 1 ? '' : 's' }}</strong>
              <button v-for="p in PRIVS" :key="p.key" class="base-btn base-btn--ghost base-btn--xs" :title="`Grant ${p.label}`" @click="bulk({ grant: [p.key] })">+{{ p.letter }}</button>
              <button class="base-btn base-btn--ghost base-btn--xs" @click="bulk({ exact: ['SELECT'] })">Read only</button>
              <button class="base-btn base-btn--ghost base-btn--xs" @click="bulk({ grant: ['SELECT', 'INSERT', 'UPDATE', 'DELETE'] })">Read &amp; write</button>
              <button class="base-btn base-btn--danger base-btn--xs" @click="bulk({ revoke: ['SELECT', 'INSERT', 'UPDATE', 'DELETE'] })">Revoke all</button>
              <span class="ta-spacer" />
              <button class="base-btn base-btn--ghost base-btn--xs" @click="selection = new Set()">Clear selection</button>
            </div>

            <EmptyState v-if="!filteredTables.length" icon="search" title="No tables match" text="Change the filters above." compact />
            <EmptyState v-else-if="!visiblePrincipals.length" icon="users" title="No users or roles match" text="Change the filters above." compact />
            <div v-else class="page-panel ta-grid-wrap">
              <table class="ta-grid">
                <thead>
                  <tr>
                    <th class="ta-grid__corner">Table</th>
                    <th
                      v-for="p in visiblePrincipals"
                      :key="p.key"
                      class="ta-grid__p"
                      :class="{ 'is-role': p.is_role }"
                      :title="[
                        p.is_role ? 'Role' : 'User',
                        p.member_of.length ? `member of ${p.member_of.join(', ')}` : '',
                        p.nias_users?.length ? `Nias: ${p.nias_users.join(', ')}` : '',
                        p.is_connection_login ? 'the connection’s own login' : '',
                        p.is_superuser ? 'superuser' : '',
                      ].filter(Boolean).join(' · ') + (canManage ? ' — click to select this column' : '')"
                      @click="selectColumn(p)"
                    >
                      <span class="ta-grid__pname">{{ p.name }}<template v-if="p.host && p.host !== '%'">@{{ p.host }}</template></span>
                      <span class="ta-grid__pmeta">{{ p.is_role ? 'role' : p.nias_users?.length ? p.nias_users[0] : p.is_superuser ? 'superuser' : 'user' }}</span>
                    </th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(t, ri) in visibleTables" :key="tkey(t)">
                    <th class="ta-grid__t" :title="canManage ? 'Click to select this row' : ''" @click="selectRow(t)">
                      <span v-if="schemas.length > 1" class="ta-muted">{{ t.schema }}.</span><span class="mono">{{ t.name }}</span>
                      <span v-if="t.is_new" class="badge badge--warning">new</span>
                      <span v-else-if="t.kind !== 'table'" class="ta-kind">{{ t.kind }}</span>
                    </th>
                    <td
                      v-for="(p, ci) in visiblePrincipals"
                      :key="p.key"
                      class="ta-cell"
                      :class="{ 'is-sel': selection.has(`${p.key}|${tkey(t)}`), 'is-ro': readOnlyCell(p, t) }"
                      @click.self="selectCell(ri, ci, $event)"
                    >
                      <span v-if="readOnlyCell(p, t)" class="ta-full" :title="p.is_superuser ? 'Superuser: full access' : 'Owner: full access'">{{ p.is_superuser ? 'super' : 'owner' }}</span>
                      <template v-else>
                        <button
                          v-for="x in PRIVS"
                          :key="x.key"
                          type="button"
                          class="lt"
                          :class="letterClass(p, t, x.key)"
                          :title="letterTitle(p, t, x.key)"
                          :disabled="!canManage"
                          @click="toggleLetter(p, t, x.key)"
                        >{{ x.letter }}</button>
                      </template>
                    </td>
                  </tr>
                </tbody>
              </table>
              <div v-if="filteredTables.length > visibleTables.length" class="ta-more">
                <button class="base-btn base-btn--ghost base-btn--sm" @click="rowLimit += 200">Show more tables ({{ filteredTables.length - visibleTables.length }} left)</button>
              </div>
            </div>
          </template>
        </template>
      </div>
    </div>

    <!-- Change tray -->
    <div v-if="stagedList.length" class="ta-tray" :class="{ open: trayOpen }">
      <button class="ta-tray__toggle" @click="trayOpen = !trayOpen">
        <span><strong>{{ stagedList.length }}</strong> change{{ stagedList.length === 1 ? '' : 's' }} not applied yet</span>
        <span class="ta-muted">{{ trayOpen ? 'Hide' : 'Review' }}</span>
      </button>
      <div v-if="trayOpen" class="ta-tray__body">
        <ul class="ta-tray__list">
          <li v-for="s in stagedList" :key="`${s.principal}|${s.schema}.${s.table}`">
            <span class="mono ta-ellipsis">{{ s.principal }}</span>
            <span class="mono ta-ellipsis ta-muted">{{ s.schema }}.{{ s.table }}</span>
            <span class="mono ta-tray__d"><span v-if="s.grant.length" class="ok">+{{ letters(s.grant) }}</span> <span v-if="s.revoke.length" class="bad">−{{ letters(s.revoke) }}</span></span>
            <button class="icon-btn" :aria-label="`Remove ${describeStaged(s)}`" @click="unstage(s)">✕</button>
          </li>
        </ul>

        <div v-if="preview" class="ta-preview">
          <div v-for="w in preview.warnings" :key="w" class="notice notice--warning">{{ w }}</div>
          <div v-if="!preview.batches.length" class="ta-muted">No SQL needed — the database already matches.</div>
          <pre v-for="(b, i) in preview.batches" :key="i" class="ta-sql"><template v-if="b.database">-- in database {{ b.database }}
</template>{{ b.statements.join(';\n') }};</pre>
          <div v-if="preview.approval_required" class="notice notice--info">An approval workflow applies to this connection, so these changes go there first.</div>
        </div>

        <div class="ta-tray__foot">
          <button class="base-btn base-btn--ghost base-btn--sm" @click="staged = {}; preview = null">Discard all</button>
          <span class="ta-spacer" />
          <button v-if="!preview" class="base-btn base-btn--primary base-btn--sm" :disabled="previewing" @click="previewPlan">{{ previewing ? 'Planning…' : 'Preview SQL' }}</button>
          <template v-else>
            <button
              v-if="preview.workflows?.length"
              class="base-btn base-btn--sm"
              :class="preview.approval_required ? 'base-btn--primary' : 'base-btn--ghost'"
              :disabled="applying || !preview.batches.length"
              @click="runPlan('request')"
            >Send to approval</button>
            <button v-if="!preview.approval_required" class="base-btn base-btn--primary base-btn--sm" :disabled="applying || !preview.batches.length" @click="runPlan('apply')">
              {{ applying ? 'Applying…' : 'Apply now' }}
            </button>
          </template>
        </div>
      </div>
    </div>

    <!-- Grant dialog -->
    <div v-if="grantDialog" class="modal-backdrop" @click.self="grantDialog = null">
      <div class="modal modal--md" role="dialog" aria-modal="true" aria-labelledby="ta-gd-title">
        <div class="modal-hd"><div id="ta-gd-title" class="modal-title">Grant {{ grantDialog.targets.length }} table{{ grantDialog.targets.length === 1 ? '' : 's' }} to…</div></div>
        <div class="modal-bd ta-gd">
          <div class="ta-seg">
            <button :class="{ on: grantDialog.preset === 'read' }" @click="grantDialog.preset = 'read'">Read only (R)</button>
            <button :class="{ on: grantDialog.preset === 'write' }" @click="grantDialog.preset = 'write'">Read &amp; write (R C U D)</button>
          </div>
          <input v-model="grantDialog.search" class="base-input" type="search" placeholder="analyst" aria-label="Filter users and roles" />
          <div class="ta-gd__list">
            <label v-for="p in grantDialogPrincipals" :key="p.key" class="ta-cbl">
              <input
                type="checkbox"
                :checked="grantDialog.principals.has(p.key)"
                @change="grantDialog.principals.has(p.key) ? grantDialog.principals.delete(p.key) : grantDialog.principals.add(p.key)"
              />
              <span class="mono">{{ p.key }}</span>
              <span class="ta-muted">{{ p.is_role ? 'role — covers its members' : 'user' }}</span>
            </label>
          </div>
        </div>
        <div class="modal-ft">
          <button class="base-btn base-btn--ghost base-btn--sm" @click="grantDialog = null">Cancel</button>
          <button class="base-btn base-btn--primary base-btn--sm" :disabled="!grantDialog.principals.size" @click="confirmGrantDialog">Add to tray</button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.ta { position: relative; }
.mono { font-family: var(--mono); }
.ta-muted { color: var(--muted); font-size: 12.5px; }
.ta-spacer { flex: 1; }
.ta-ellipsis { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; min-width: 0; }
.ta-loading { padding: 48px; text-align: center; color: var(--muted); }
.ta-count { margin-left: 6px; font-size: 11.5px; padding: 0 6px; border-radius: 6px; background: var(--warning-bg); color: var(--warning); }
.ta-link { border: 0; background: none; padding: 0; color: var(--accent); font: inherit; font-size: 12.5px; cursor: pointer; text-decoration: none; }
.ta-link:hover { text-decoration: underline; }
.ta-p { margin: 0 0 8px; }

.ta-section { display: flex; flex-direction: column; gap: 10px; }
.ta-h { font-size: 14.5px; font-weight: 600; margin: 4px 0 0; display: flex; gap: 8px; align-items: center; }
.ta-h span { font-size: 12px; font-weight: 500; color: var(--muted); }

.ta-req { padding: 14px 16px; display: flex; flex-direction: column; gap: 10px; }
.ta-req.is-focused, .ta-row.is-focused { box-shadow: 0 0 0 2px var(--accent); transition: box-shadow 0.3s; }
.ta-req__head { display: flex; justify-content: space-between; gap: 12px; flex-wrap: wrap; font-size: 13.5px; }
.ta-req__reason { margin: 0; color: var(--text-2); font-size: 13px; }
.ta-req__items { border-collapse: collapse; font-size: 13px; width: 100%; }
.ta-req__items th { text-align: left; font-weight: 500; font-size: 12px; color: var(--muted); padding: 4px 8px 6px 0; }
.ta-req__items td { padding: 6px 8px 6px 0; border-top: 1px solid var(--border); }
.ta-req__foot { display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.ta-grantee { display: inline-flex; gap: 8px; align-items: center; white-space: nowrap; }
.ta-grantee .base-select { width: auto; }
.ta-db { width: auto; min-width: 140px; }
.ta-decline { width: 280px; }
.ta-hint { font-size: 12.5px; color: var(--text-2); background: var(--surface-2); border-radius: 8px; padding: 8px 10px; display: flex; gap: 8px; flex-wrap: wrap; align-items: center; }

.ta-pills { display: inline-flex; gap: 4px; }
.pill { width: 26px; height: 24px; border-radius: 6px; display: inline-flex; align-items: center; justify-content: center; font: 600 12px var(--mono); border: 1px dashed var(--border-2); color: var(--muted); background: transparent; cursor: pointer; }
.pill--cart { border: 1px solid var(--accent); background: var(--accent-bg); color: var(--accent); }

.ta-rows { display: flex; flex-direction: column; }
.ta-row { display: flex; align-items: center; gap: 10px; padding: 9px 14px; font-size: 13px; border-top: 1px solid var(--border); min-width: 0; }
.ta-rows .ta-row:first-child { border-top: 0; }
.ta-row.is-picked { background: var(--accent-bg); }
.ta-newbar { display: flex; align-items: center; gap: 8px; padding: 10px 14px; flex-wrap: wrap; background: var(--surface-2); border-radius: 12px 12px 0 0; }
.ta-copy { width: auto; min-width: 200px; }
.ta-cbl { display: inline-flex; align-items: center; gap: 6px; font-size: 13px; cursor: pointer; }

.ta-toolbar { display: flex; gap: 10px; align-items: center; flex-wrap: wrap; }
.ta-search { width: 200px; }
.ta-seg { display: inline-flex; border: 1px solid var(--border-2); border-radius: 8px; overflow: hidden; }
.ta-seg button { border: 0; background: transparent; color: var(--text-2); font: inherit; font-size: 13px; padding: 6px 12px; cursor: pointer; }
.ta-seg button + button { border-left: 1px solid var(--border-2); }
.ta-seg button.on { background: var(--accent-bg); color: var(--accent); }
.ta-legend { display: flex; gap: 14px; flex-wrap: wrap; align-items: center; font-size: 12px; color: var(--text-2); }
.ta-legend span { display: inline-flex; align-items: center; gap: 4px; }
.ta-legend .lt { cursor: default; }

.ta-selbar { display: flex; align-items: center; gap: 6px; padding: 8px 12px; border: 1px solid var(--accent); background: var(--accent-bg); border-radius: 8px; position: sticky; top: 0; z-index: 3; flex-wrap: wrap; }

.ta-grid-wrap { overflow: auto; max-height: calc(100dvh - 320px); }
.ta-grid { border-collapse: separate; border-spacing: 0; font-size: 12.5px; }
.ta-grid th, .ta-grid td { border-bottom: 1px solid var(--border); border-right: 1px solid var(--border); }
.ta-grid thead th { position: sticky; top: 0; background: var(--surface-2); z-index: 2; }
.ta-grid__corner { left: 0; z-index: 3 !important; text-align: left; padding: 8px 12px; font-weight: 500; min-width: 220px; }
.ta-grid__p { padding: 6px 8px; min-width: 116px; max-width: 140px; text-align: center; cursor: pointer; font-weight: 500; }
.ta-grid__p:hover { background: var(--hover); }
.ta-grid__pname { display: block; font-family: var(--mono); font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--text); }
.ta-grid__p.is-role .ta-grid__pname { font-weight: 600; }
.ta-grid__pmeta { display: block; font-size: 11px; color: var(--muted); font-weight: 400; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.ta-grid__t { position: sticky; left: 0; background: var(--surface); z-index: 1; text-align: left; font-weight: 400; padding: 6px 12px; white-space: nowrap; cursor: pointer; }
.ta-grid__t:hover { background: var(--hover); }
.ta-grid__t .badge { margin-left: 6px; }
.ta-kind { margin-left: 6px; font-size: 11px; color: var(--muted); }
.ta-cell { padding: 4px 6px; text-align: center; white-space: nowrap; cursor: cell; }
.ta-cell.is-sel { background: var(--accent-bg); box-shadow: inset 0 0 0 1px var(--accent); }
.ta-cell.is-ro { cursor: default; }
.ta-full { font-size: 11px; color: var(--muted); }
.ta-more { padding: 12px; text-align: center; }

.lt { width: 20px; height: 20px; margin: 0 1px; border-radius: 5px; border: 1px solid transparent; background: transparent; color: var(--border-2); font: 600 11px var(--mono); cursor: pointer; display: inline-flex; align-items: center; justify-content: center; font-style: normal; padding: 0; }
.lt:disabled { cursor: default; }
.lt:not(:disabled):not(.l-add):hover { border-color: var(--accent); color: var(--accent); }
.l-add:hover { opacity: 0.85; }
.l-direct { background: var(--success-bg); color: var(--success); }
.l-inherit { color: var(--success); border: 1px dashed var(--success); opacity: 0.85; }
.l-pending { background: var(--warning-bg); color: var(--warning); }
.l-add { background: var(--accent); color: var(--accent-fg); }
.l-del { background: var(--danger-bg); color: var(--danger); text-decoration: line-through; border: 1px solid var(--danger); }

.ta-tray { position: absolute; right: 20px; bottom: 20px; width: min(520px, calc(100% - 40px)); background: var(--surface); border: 1px solid var(--border-2); border-radius: 12px; box-shadow: var(--shadow-md); z-index: 30; display: flex; flex-direction: column; max-height: calc(100% - 40px); }
.ta-tray__toggle { display: flex; align-items: center; gap: 8px; justify-content: space-between; border: 0; background: transparent; font: inherit; font-size: 13.5px; padding: 12px 16px; cursor: pointer; color: var(--text); text-align: left; }
.ta-tray__toggle strong { color: var(--accent); }
.ta-tray__body { border-top: 1px solid var(--border); display: flex; flex-direction: column; min-height: 0; }
.ta-tray__list { list-style: none; margin: 0; padding: 6px 0; overflow: auto; max-height: 220px; }
.ta-tray__list li { display: grid; grid-template-columns: 1fr 1.2fr auto 28px; gap: 8px; align-items: center; padding: 4px 16px; font-size: 12.5px; }
.ta-tray__d .ok { color: var(--success); }
.ta-tray__d .bad { color: var(--danger); }
.ta-preview { padding: 8px 16px; display: flex; flex-direction: column; gap: 8px; overflow: auto; max-height: 260px; border-top: 1px solid var(--border); }
.ta-sql { margin: 0; padding: 10px 12px; background: var(--surface-2); border-radius: 8px; font: 12px/1.55 var(--mono); white-space: pre-wrap; word-break: break-word; }
.ta-tray__foot { display: flex; gap: 8px; align-items: center; padding: 10px 16px; border-top: 1px solid var(--border); }

.ta-gd { display: flex; flex-direction: column; gap: 10px; }
.ta-gd__list { display: flex; flex-direction: column; gap: 6px; max-height: 300px; overflow: auto; border: 1px solid var(--border); border-radius: 8px; padding: 8px 10px; }

@media (max-width: 720px) {
  .ta-search, .ta-decline { width: 100%; }
}
</style>
