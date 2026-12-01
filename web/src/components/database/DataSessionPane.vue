<script setup lang="ts">
import { ref, computed, watch, nextTick, onMounted, onBeforeUnmount, defineAsyncComponent } from 'vue'
import axios from 'axios'
import SchemaTree from '@/components/database/SchemaTree.vue'
import DataTable from '@/components/database/DataTable.vue'
import QueryEditor from '@/components/database/QueryEditor.vue'
import VirtualTable from '@/components/database/VirtualTable.vue'
import SQLPanel from '@/components/database/SQLPanel.vue'
import ExplainTree from '@/components/database/ExplainTree.vue'
import ResultChart from '@/components/ui/ResultChart.vue'
import ColumnProfiler from '@/components/ui/ColumnProfiler.vue'
import PermissionDeniedHint from '@/components/ui/PermissionDeniedHint.vue'
import { useRouter } from 'vue-router'
import { pendingAIAnalytics } from '@/composables/usePendingAIAnalytics'
import { useSchema } from '@/composables/useSchema'
import { useForeignKeys } from '@/composables/useForeignKeys'
import { useConnections } from '@/composables/useConnections'
import { useToast } from '@/composables/useToast'
import { readableError } from '@/utils/httpError'
import type { SQLPanelPayload } from '@/components/database/SQLPanel.vue'

type ImportRow = (string | number | null)[]

type DataSessionTab = 'data' | 'explorer' | 'schema' | 'sql' | 'er'

// Loaded on demand — the ER canvas is only needed once a Diagram tab is opened.
const ERDiagramView = defineAsyncComponent(() => import('@/views/ERDiagramView.vue'))

const props = defineProps<{ connId: number | null; darkMode: boolean; active?: boolean; initialSQL?: string | null; initialDb?: string; initialTable?: string; initialTab?: DataSessionTab }>()
const emit = defineEmits<{
  (e: 'table-selected', db: string, table: string): void
  (e: 'tab-selected', tab: DataSessionTab): void
}>()

const { connections } = useConnections()
const { fetchTableData, fetchTableColumns, columns: schemaColumns, error: schemaError, fetchColumns } = useSchema()
const { fetchFKs, isFKColumn } = useForeignKeys()
const toast = useToast()
const router = useRouter()

const activeConn = computed(() =>
  props.connId ? connections.value.find(c => c.id === props.connId) ?? null : null
)
function isNonSqlDriver(driver: string) {
  return driver === 'redis' || driver === 'memcache' || driver === 'kafka' || driver === 'mongodb' || driver === 'cassandra' || driver === 'elasticsearch' || driver === 'opensearch' || driver === 's3_aws' || driver === 's3_gcp' || driver === 's3_oss' || driver === 's3_obs' || driver === 'alibaba_sls'
}

const supportsRelationalSchema = computed(() => !!activeConn.value && !isNonSqlDriver(activeConn.value.driver))

// ── Data browser state (multi-tab) ────────────────────────────────
interface TableTab {
  id: string
  db: string
  table: string
  columns: string[]
  rows: unknown[][]
  totalRows: number
  page: number
  pageSize: number
  sortBy: string | undefined
  sortDir: 'asc' | 'desc'
  whereClause: string
  whereInput: string
  filterError: string
  filterMode: 'search' | 'sql'
  loading: boolean
  editMode: boolean
  pkColumn: string
  dataTableColumns: Array<{ name: string; data_type: string }>
  hasUnsavedEdits: boolean
  sqlText: string
  /** Last SQL written into the editor from the grid state; the editor keeps
   *  following the grid while its text still equals this (not hand-edited). */
  autoSql: string
  sqlRunning: boolean
  sqlError: string
  sqlMode: boolean
}

let tableTabCounter = 0
const tableTabs = ref<TableTab[]>([])
const activeTableTabId = ref<string>('')
const activeTab = computed(() => tableTabs.value.find(t => t.id === activeTableTabId.value) ?? null)
const dataTableRefs = ref<Record<string, InstanceType<typeof DataTable>>>({})
const browseSqlEditorRefs = ref<Record<string, InstanceType<typeof QueryEditor>>>({})

// Keep a virtual `selected` alias so legacy references (SQLPanel default-db, ColumnProfiler, etc.) still work
const selected = computed(() => activeTab.value ? { db: activeTab.value.db, table: activeTab.value.table } : null)

const activeSubTab = ref<string>('data')
const sidebarVisible = ref(true)
let suppressSubTabGuard = false
let suppressSubTabTableSelect = false

watch(() => props.connId, () => {
  tableTabs.value = []
  activeTableTabId.value = ''
  dataTableRefs.value = {}
  schemaSelected.value = null
  erViewTabs.value = []
})

async function loadData(tab?: TableTab, opts: { syncSql?: boolean } = {}) {
  // Resolve through the reactive array — a plain object reference bypasses
  // Vue's Proxy so mutations won't trigger re-renders.
  const raw = tab ?? activeTab.value
  const t = raw ? (tableTabs.value.find(t => t.id === raw.id) ?? null) : null
  if (!t || !props.connId) return
  t.loading = true
  t.filterError = ''
  const input = t.whereClause || undefined
  const searchArg = t.filterMode === 'search' ? input : undefined
  const whereArg = t.filterMode === 'sql' ? input : undefined
  const data = await fetchTableData(props.connId, t.db, t.table, t.page, t.pageSize, t.sortBy, t.sortDir, whereArg, searchArg)
  if (data) {
    t.columns = data.columns ?? []; t.rows = data.rows ?? []; t.totalRows = data.total_rows ?? 0; t.sqlMode = false
    // Mirror the grid's query (search / WHERE filter, sort, page) in the SQL
    // editor: always after a filter, sort or page change, otherwise only while
    // the editor still holds the previous auto-generated SQL.
    if (typeof data.sql === 'string' && data.sql && (opts.syncSql || t.sqlText.trim() === t.autoSql.trim())) {
      t.sqlText = data.sql
      t.autoSql = data.sql
    }
  }
  else if (schemaError.value) { t.filterError = schemaError.value }
  t.loading = false
}

// ── Browse SQL panel (query editor above the data grid) ──────────
const browseSqlVisible = ref(true)

function defaultBrowseSQL(db: string, table: string) {
  const qualified = `${db}.${table}`
  return activeConn.value?.driver === 'mssql'
    ? `SELECT TOP 100 * FROM ${qualified};`
    : `SELECT * FROM ${qualified} LIMIT 100;`
}

async function runBrowseSQL(sqlArg?: string) {
  const t = activeTab.value
  if (!t || !props.connId) return
  // Ctrl+Enter already passes the cursor's active statement (comment-stripped)
  // via QueryEditor's @run handler. The toolbar "Run" button calls this with
  // no argument, so it must resolve the same way instead of falling back to
  // t.sqlText raw — otherwise clicking Run sends the whole box verbatim,
  // including any commented-out or extra statements sitting above the one
  // you meant to run.
  const sql = (sqlArg ?? browseSqlEditorRefs.value[t.id]?.getActiveSQL() ?? t.sqlText).trim()
  if (!sql) return
  if (!confirmDiscardPendingEdits('run this query')) return
  t.hasUnsavedEdits = false
  t.sqlRunning = true
  t.sqlError = ''
  try {
    const { data } = await axios.post<{ columns: string[]; rows: unknown[][]; row_count: number; duration_ms: number }>(
      `/api/connections/${props.connId}/query`,
      { sql },
    )
    t.columns = data.columns ?? []
    t.rows = data.rows ?? []
    t.totalRows = data.row_count ?? t.rows.length
    t.page = 1
    t.sqlMode = true
    axios.post(`/api/connections/${props.connId}/history`, {
      sql, duration_ms: data.duration_ms, row_count: data.row_count,
    }).catch(() => {})
  } catch (e) {
    t.sqlError = readableError(e, { action: 'Run query', fallback: 'Query failed' })
  } finally {
    t.sqlRunning = false
  }
}

function resetBrowseSQL() {
  const t = activeTab.value; if (!t) return
  if (!confirmDiscardPendingEdits('reset to table browse')) return
  t.hasUnsavedEdits = false
  t.sqlText = defaultBrowseSQL(t.db, t.table)
  t.sqlError = ''
  t.page = 1
  loadData(undefined, { syncSql: true })
}

function applyFilter() {
  const t = activeTab.value; if (!t) return
  t.whereClause = t.whereInput.trim()
  t.page = 1
  loadData(undefined, { syncSql: true })
}

function clearFilter() {
  const t = activeTab.value; if (!t) return
  t.whereInput = ''
  t.whereClause = ''
  t.filterError = ''
  t.page = 1
  loadData(undefined, { syncSql: true })
}

function toggleFilterMode() {
  const t = activeTab.value; if (!t) return
  t.whereInput = ''
  t.whereClause = ''
  t.filterError = ''
  t.filterMode = t.filterMode === 'search' ? 'sql' : 'search'
}

function confirmDiscardPendingEdits(actionLabel = 'continue') {
  if (!activeTab.value?.hasUnsavedEdits) return true
  return window.confirm(`You have unsaved row edits. Discard them and ${actionLabel}?`)
}

async function handleSelectTable(payload: { db: string; table: string }, openInEditMode = false) {
  // If the table is already open in a tab, just switch to it
  const existing = tableTabs.value.find(t => t.db === payload.db && t.table === payload.table)
  if (existing) {
    activeTableTabId.value = existing.id
    emit('table-selected', payload.db, payload.table)
    return
  }
  // Create a new tab
  const id = `tt-${++tableTabCounter}`
  const newTab: TableTab = {
    id, db: payload.db, table: payload.table,
    columns: [], rows: [], totalRows: 0,
    page: 1, pageSize: 100,
    sortBy: undefined, sortDir: 'asc',
    whereClause: '', whereInput: '', filterError: '', filterMode: 'search',
    loading: false, editMode: openInEditMode,
    pkColumn: '', dataTableColumns: [], hasUnsavedEdits: false,
    sqlText: defaultBrowseSQL(payload.db, payload.table), autoSql: defaultBrowseSQL(payload.db, payload.table), sqlRunning: false, sqlError: '', sqlMode: false,
  }
  tableTabs.value.push(newTab)
  activeTableTabId.value = id
  await nextTick()
  loadData(newTab)
  if (props.connId) {
    const cols = await fetchTableColumns(props.connId, payload.db, payload.table)
    const tab = tableTabs.value.find(t => t.id === id)
    if (tab) {
      tab.dataTableColumns = cols.map((column: any) => ({ name: column.name, data_type: column.data_type }))
      if (schemaError.value) toast.error(schemaError.value)
      fetchFKs(props.connId, payload.db)
      const pk = cols?.find((c: any) => c.is_primary_key)
      tab.pkColumn = pk?.name ?? (cols?.[0]?.name ?? '')
    }
  }
  emit('table-selected', payload.db, payload.table)
}

function closeTableTab(id: string) {
  const tab = tableTabs.value.find(t => t.id === id)
  if (tab?.hasUnsavedEdits && !confirm('This table has unsaved edits. Close anyway?')) return
  const idx = tableTabs.value.findIndex(t => t.id === id)
  if (idx === -1) return
  tableTabs.value.splice(idx, 1)
  delete dataTableRefs.value[id]
  if (activeTableTabId.value === id) {
    activeTableTabId.value = tableTabs.value[Math.max(0, idx - 1)]?.id ?? ''
  }
}

function handleSort(col: string, dir: 'asc' | 'desc') {
  const t = activeTab.value; if (!t) return
  if (!confirmDiscardPendingEdits('change sorting')) return
  t.hasUnsavedEdits = false
  t.sortBy = col; t.sortDir = dir; t.page = 1; loadData(undefined, { syncSql: true })
}
function handlePageChange(p: number) {
  const t = activeTab.value; if (!t) return
  if (!confirmDiscardPendingEdits('change page')) return
  t.hasUnsavedEdits = false
  t.page = p; loadData(undefined, { syncSql: true })
}
function handlePageSizeChange(size: number) {
  const t = activeTab.value; if (!t) return
  if (!confirmDiscardPendingEdits('change page size')) return
  t.hasUnsavedEdits = false
  t.pageSize = size; t.page = 1; loadData(undefined, { syncSql: true })
}
function handleRefreshData() {
  if (!confirmDiscardPendingEdits('refresh the table')) return
  if (activeTab.value) activeTab.value.hasUnsavedEdits = false
  loadData()
}

function handleAddDataRow() {
  if (activeTableTabId.value) dataTableRefs.value[activeTableTabId.value]?.startAddRow()
}
function handleToggleEditMode() {
  const t = activeTab.value; if (!t) return
  if (t.editMode && !confirmDiscardPendingEdits('exit edit mode')) return
  if (t.editMode) t.hasUnsavedEdits = false
  t.editMode = !t.editMode
}

function inferColumnsFromTypeError(message: string, values: Record<string, unknown>) {
  if (/Field\/column:/i.test(message)) return ''
  const match = message.match(/invalid input syntax for type\s+([a-zA-Z0-9_ ]+):\s*"([^"]*)"/i)
  if (!match) return ''
  const failedType = match[1].trim().toLowerCase()
  const failedValue = match[2]
  const typeAliases: Record<string, string[]> = {
    timestamp: ['timestamp', 'datetime'],
    date: ['date'],
    time: ['time'],
    integer: ['int', 'serial'],
    bigint: ['bigint', 'bigserial'],
    numeric: ['numeric', 'decimal', 'double', 'real', 'float'],
    boolean: ['bool'],
  }
  const needles = typeAliases[failedType] ?? [failedType]
  const candidates = (activeTab.value?.dataTableColumns ?? [])
    .filter((column: { name: string; data_type: string }) => {
      if (!Object.prototype.hasOwnProperty.call(values, column.name)) return false
      if (String(values[column.name] ?? '') !== failedValue) return false
      const dataType = column.data_type.toLowerCase()
      return needles.some((needle) => dataType.includes(needle))
    })
    .map((column: { name: string }) => column.name)
  return candidates.join(', ')
}

function columnTypeMap(tab: TableTab): Record<string, string> {
  return Object.fromEntries(tab.dataTableColumns.map(c => [c.name, c.data_type]))
}

function rowSaveError(error: unknown, action: string, fallback: string, values: Record<string, unknown>) {
  const message = readableError(error, { action, fallback })
  const columns = inferColumnsFromTypeError(message, values)
  return columns ? `${message}\nField/column: ${columns}` : message
}

// Patch the edited row in place so it keeps its position in the grid instead of
// jumping after a full reload (the DB may return a different order). Returns
// false when the row can't be located, so the caller can fall back to a reload.
function applyRowUpdateInPlace(t: TableTab, pkValue: unknown, updates: Record<string, unknown>): boolean {
  const pkIdx = t.columns.indexOf(t.pkColumn)
  if (pkIdx < 0) return false
  const rowIdx = t.rows.findIndex((r) => String((r as unknown[])[pkIdx]) === String(pkValue))
  if (rowIdx < 0) return false
  const newRow = [...(t.rows[rowIdx] as unknown[])]
  for (const [col, val] of Object.entries(updates)) {
    const cIdx = t.columns.indexOf(col)
    if (cIdx >= 0) newRow[cIdx] = val
  }
  const newRows = t.rows.slice()
  newRows[rowIdx] = newRow
  t.rows = newRows
  return true
}

async function handleSaveRow(payload: { pkValue: unknown; updates: Record<string, unknown> }) {
  const t = activeTab.value; if (!t || !props.connId) return
  try {
    await axios.put(`/api/connections/${props.connId}/schema/${t.db}/tables/${t.table}/rows`, { pk_column: t.pkColumn, pk_value: payload.pkValue, updates: payload.updates })
    t.hasUnsavedEdits = false
    toast.success('Row updated')
    if (!applyRowUpdateInPlace(t, payload.pkValue, payload.updates)) loadData()
  } catch (e) { toast.error(rowSaveError(e, 'Update row', 'Update failed', payload.updates)) }
}

async function handleSaveAllRows(payload: Array<{ pkValue: unknown; updates: Record<string, unknown> }>) {
  const t = activeTab.value; if (!t || !props.connId || !payload.length) return
  try {
    await Promise.all(payload.map((item) =>
      axios.put(`/api/connections/${props.connId}/schema/${t.db}/tables/${t.table}/rows`, {
        pk_column: t.pkColumn,
        pk_value: item.pkValue,
        updates: item.updates,
      }),
    ))
    t.hasUnsavedEdits = false
    toast.success(`${payload.length} row${payload.length > 1 ? 's' : ''} updated`)
    let allApplied = true
    for (const item of payload) {
      if (!applyRowUpdateInPlace(t, item.pkValue, item.updates)) allApplied = false
    }
    if (!allApplied) loadData()
  } catch (e) {
    toast.error(readableError(e, { action: 'Bulk update rows', fallback: 'Bulk update failed' }))
  }
}

async function handleDeleteRow(payload: { pkValue: unknown }) {
  const t = activeTab.value; if (!t || !props.connId) return
  if (!confirm('Delete this row?')) return
  try {
    await axios.delete(`/api/connections/${props.connId}/schema/${t.db}/tables/${t.table}/rows`, { data: { pk_column: t.pkColumn, pk_value: payload.pkValue } })
    toast.success('Row deleted'); loadData()
  } catch (e) { toast.error(readableError(e, { action: 'Delete row', fallback: 'Delete failed' })) }
}

async function handleAddRow(payload: { values: Record<string, unknown> }) {
  const t = activeTab.value; if (!t || !props.connId) return
  try {
    await axios.post(`/api/connections/${props.connId}/schema/${t.db}/tables/${t.table}/rows`, { values: payload.values })
    toast.success('Row inserted'); loadData()
  } catch (e) { toast.error(rowSaveError(e, 'Insert row', 'Insert failed', payload.values)) }
}

// ── Schema tab state ──────────────────────────────────────────────
const schemaSelected = ref<{ db: string; table: string; type: string } | null>(null)
const schemaLoadingCols = ref(false)
const schemaTreeRefreshKey = ref(0)

async function handleSchemaSelectTable(payload: { db: string; table: string; type?: string }) {
  schemaSelected.value = { db: payload.db, table: payload.table, type: payload.type ?? 'table' }
  schemaLoadingCols.value = true
  await fetchColumns(props.connId ?? 0, payload.db, payload.table)
  if (schemaError.value) toast.error(schemaError.value)
  schemaLoadingCols.value = false
  emit('table-selected', payload.db, payload.table)
}

const schemaColumnRows = computed(() =>
  schemaColumns.value.map((c: any) => [c.name, c.data_type, c.is_nullable ? 'YES' : 'NO', c.is_primary_key ? '✓' : '', c.default_value ?? ''])
)

// ── Schema Explorer state (full metadata) ────────────────────────
import SchemaExplorerTree from '@/components/database/SchemaExplorerTree.vue'
import { useSchema as useSchemaExplorer } from '@/composables/useSchema'

const { 
  databases, 
  loadingSchema, 
  metadata, 
  objectDetail, 
  error: explorerError,
  fetchSchema: fetchSchemaList, 
  fetchMetadata, 
  fetchObjectDetail 
} = useSchemaExplorer()

async function handleSQLSchemaChanged() {
  schemaTreeRefreshKey.value += 1
  if (!props.connId) return
  await fetchSchemaList(props.connId, { refresh: true })
  if (explorerError.value) toast.error(explorerError.value)
}

const activeDatabase = ref('')
const selectedObjectKey = ref('')
const detailLoading = ref(false)

async function ensureExplorerReady() {
  if (!props.connId || !supportsRelationalSchema.value) return
  if (!databases.value.length) {
    await fetchSchemaList(props.connId)
    if (explorerError.value) toast.error(explorerError.value)
  }
  if (!activeDatabase.value) {
    activeDatabase.value = databases.value[0]?.name ?? ''
    return
  }
  if (!metadata.value) {
    const catalog = await fetchMetadata(props.connId, activeDatabase.value)
    const firstItem = catalog?.groups.find(group => group.items.length > 0)?.items[0]
    if (firstItem) {
      await selectSchemaObject({ type: firstItem.type, name: firstItem.name })
    }
  }
}

watch([() => props.connId, () => props.active, supportsRelationalSchema], async ([id, isActive, canLoad]) => {
  metadata.value = null
  objectDetail.value = null
  selectedObjectKey.value = ''
  activeDatabase.value = ''
  // Load schema list eagerly so Explorer + Schema tabs have data immediately
  if (!id || !canLoad) return
  await fetchSchemaList(id)
  if (explorerError.value) toast.error(explorerError.value)
  activeDatabase.value = databases.value[0]?.name ?? ''
  if (isActive && activeSubTab.value === 'explorer') {
    await ensureExplorerReady()
  }
}, { immediate: true })

watch(activeDatabase, async (dbName) => {
  metadata.value = null
  objectDetail.value = null
  selectedObjectKey.value = ''
  if (!props.connId || !dbName) return
  const catalog = await fetchMetadata(props.connId, dbName)
  if (explorerError.value) toast.error(explorerError.value)
  const firstItem = catalog?.groups.find(group => group.items.length > 0)?.items[0]
  if (firstItem) {
    await selectSchemaObject({ type: firstItem.type, name: firstItem.name })
  }
})

async function selectSchemaObject(payload: { type: string; name: string }) {
  if (!props.connId || !activeDatabase.value) return
  selectedObjectKey.value = `${payload.type}:${payload.name}`
  detailLoading.value = true
  await fetchObjectDetail(props.connId, activeDatabase.value, payload.type, payload.name)
  if (explorerError.value) toast.error(explorerError.value)
  detailLoading.value = false
}

function rowsForProperties(properties: any[]) {
  return properties.map((property) => [property.label, property.value])
}

const indexRows = computed(() => (objectDetail.value?.indexes ?? []).map((index) => [
  index.name,
  index.table_name,
  index.method,
  index.is_unique ? 'YES' : 'NO',
  index.is_primary ? 'YES' : '',
  (index.columns ?? []).join(', '),
]))

const constraintRows = computed(() => (objectDetail.value?.constraints ?? []).map((constraint) => [
  constraint.name,
  constraint.constraint_type,
  (constraint.columns ?? []).join(', '),
  constraint.referenced_table ?? '',
  constraint.definition,
]))

const triggerRows = computed(() => (objectDetail.value?.triggers ?? []).map((trigger) => [
  trigger.name,
  trigger.table_name,
  trigger.timing,
  trigger.events,
]))

const sequenceRows = computed(() => (objectDetail.value?.sequences ?? []).map((sequence) => [
  sequence.name,
  sequence.start_value,
  sequence.increment_by,
  sequence.cache_size,
  sequence.cycle ? 'YES' : 'NO',
  sequence.owned_by ?? '',
]))

const copiedDDL = ref(false)
async function copyDDL(text: string) {
  try {
    await navigator.clipboard.writeText(text)
    copiedDDL.value = true
    setTimeout(() => { copiedDDL.value = false }, 1500)
  } catch {
    toast.error('Failed to copy')
  }
}

const columnDetailRows = computed(() => (objectDetail.value?.columns ?? []).map((column) => [
  column.name,
  column.data_type,
  column.is_nullable ? 'YES' : 'NO',
  column.is_primary_key ? 'YES' : '',
  column.default_value ?? '',
]))

// ── Import ────────────────────────────────────────────────────────
const importOpen = ref(false)
const importColumns = ref<string[]>([])
const importRows = ref<ImportRow[]>([])
const importError = ref('')
const importLoading = ref(false)
const importDragOver = ref(false)

function openImport() { importColumns.value = []; importRows.value = []; importError.value = ''; importOpen.value = true }
function onImportDrop(e: DragEvent) { importDragOver.value = false; const f = e.dataTransfer?.files[0]; if (f) parseImportFile(f) }
function onImportFilePick(e: Event) { const f = (e.target as HTMLInputElement).files?.[0]; if (f) parseImportFile(f) }
function parseImportFile(file: File) {
  importError.value = ''
  const reader = new FileReader()
  reader.onload = () => {
    try { file.name.endsWith('.json') ? parseJSON(reader.result as string) : parseCSV(reader.result as string) }
    catch (e: any) { importError.value = e.message ?? 'Parse error' }
  }
  reader.readAsText(file)
}
function parseCSV(text: string) {
  const lines = text.trim().split('\n')
  if (lines.length < 2) throw new Error('CSV must have header and at least one row')
  importColumns.value = lines[0].split(',').map(c => c.trim().replace(/^"|"$/g, ''))
  importRows.value = lines.slice(1).map(line => line.split(',').map(cell => { const v = cell.trim().replace(/^"|"$/g, ''); return v === '' ? null : isNaN(Number(v)) ? v : Number(v) }))
}
function parseJSON(text: string) {
  const arr: Record<string, unknown>[] = Array.isArray(JSON.parse(text)) ? JSON.parse(text) : [JSON.parse(text)]
  if (!arr.length) throw new Error('Empty JSON array')
  importColumns.value = Object.keys(arr[0])
  importRows.value = arr.map(row => importColumns.value.map(c => row[c] as any))
}
async function confirmImport() {
  if (!selected.value || !props.connId) return
  importLoading.value = true; importError.value = ''
  try {
    const { data } = await axios.post(`/api/connections/${props.connId}/schema/${selected.value.db}/tables/${selected.value.table}/import`, { columns: importColumns.value, rows: importRows.value, skip_errors: true })
    toast.success(`Imported ${data.inserted} rows`)
    if (data.errors?.length) toast.error(`${data.errors.length} rows skipped`)
    importOpen.value = false; loadData()
  } catch (e) { importError.value = readableError(e, { action: 'Import rows', fallback: 'Import failed' }) }
  finally { importLoading.value = false }
}

const exportAllRows = ref(false)
const exportingAll = ref(false)
const MAX_EXPORT_ROWS = 20000
const EXPORT_PAGE_SIZE = 1000

async function fetchAllRowsForExport(t: TableTab): Promise<{ columns: string[]; rows: unknown[][] } | null> {
  if (!props.connId) return null
  if (t.totalRows > MAX_EXPORT_ROWS) {
    toast.error(`This table has ${t.totalRows.toLocaleString()} rows — exporting more than ${MAX_EXPORT_ROWS.toLocaleString()} at once isn't supported. Narrow it down with a filter first.`)
    return null
  }
  const input = t.whereClause || undefined
  const searchArg = t.filterMode === 'search' ? input : undefined
  const whereArg = t.filterMode === 'sql' ? input : undefined
  const pages = Math.max(1, Math.ceil(t.totalRows / EXPORT_PAGE_SIZE))
  let columns: string[] = t.columns
  let rows: unknown[][] = []
  exportingAll.value = true
  try {
    for (let p = 1; p <= pages; p++) {
      const data = await fetchTableData(props.connId, t.db, t.table, p, EXPORT_PAGE_SIZE, t.sortBy, t.sortDir, whereArg, searchArg)
      if (!data) { toast.error('Failed to fetch all rows for export'); return null }
      columns = data.columns ?? columns
      rows = rows.concat(data.rows ?? [])
    }
  } finally {
    exportingAll.value = false
  }
  return { columns, rows }
}

async function resolveExportRows(t: TableTab): Promise<{ columns: string[]; rows: unknown[][] } | null> {
  if (!exportAllRows.value) return t.rows.length ? { columns: t.columns, rows: t.rows } : null
  return fetchAllRowsForExport(t)
}

async function exportCsv() { const t = activeTab.value; if (!t) return; const data = await resolveExportRows(t); if (!data) return; const { downloadCSV } = await import('@/utils/export'); downloadCSV(data.columns, data.rows, t.table); toast.success('CSV exported') }
async function exportJson() { const t = activeTab.value; if (!t) return; const data = await resolveExportRows(t); if (!data) return; const { downloadJSON } = await import('@/utils/export'); downloadJSON(data.columns, data.rows, t.table); toast.success('JSON exported') }
async function exportExcel() { const t = activeTab.value; if (!t) return; const data = await resolveExportRows(t); if (!data) return; const { downloadExcel } = await import('@/utils/export'); downloadExcel(data.columns, data.rows, t.table); toast.success('Excel exported') }
async function exportSql() { const t = activeTab.value; if (!t) return; const data = await resolveExportRows(t); if (!data) return; const { downloadSQL } = await import('@/utils/export'); downloadSQL(data.columns, data.rows, t.table, t.table, activeConn.value?.driver); toast.success('SQL exported') }

// ── Sub-tab + SQL tabs ────────────────────────────────────────────
type ResultKind = 'query' | 'explain' | 'stream' | 'script' | 'history' | 'saved' | 'error' | 'chart'
interface PinnedResult { id: string; label: string; columns: string[]; rows: unknown[][] }
interface SQLViewTab { id: string; label: string; result: SQLPanelPayload | null; activeResultTab: ResultKind; sqlHeight: number; pinnedResults: PinnedResult[]; diffLeft: string; diffRight: string; initialSQL?: string; sqlEditMode?: boolean; sqlEditPkColumn?: string; sqlEditTarget?: SQLEditTarget; sqlDirtyCount?: number }
interface SQLEditTarget { db: string; table: string }
interface PersistedSQLTab { label: string; result: SQLPanelPayload | null; activeResultTab: ResultKind; sqlHeight: number; pinnedResults: PinnedResult[]; diffLeft: string; diffRight: string; sql: string }
interface PersistedSQLState { tabs: PersistedSQLTab[]; activeIndex: number }

const sqlViewTabs = ref<SQLViewTab[]>([])
const sqlPanelRefs = ref<Record<string, InstanceType<typeof SQLPanel>>>({})
const sqlVTableRefs = ref<Record<string, InstanceType<typeof VirtualTable>>>({})
let sqlTabCounter = 0
let restoringSQLState = false

function sqlStateKey() {
  return props.connId ? `dsp_sql_state:${props.connId}` : ''
}

function trimPersistedResult(result: SQLPanelPayload | null): SQLPanelPayload | null {
  if (!result) return null
  if (result.kind === 'query') {
    return { ...result, rows: result.rows.slice(0, 1000), row_count: result.row_count }
  }
  if (result.kind === 'stream') {
    return { ...result, rows: result.rows.slice(0, 1000), count: result.count }
  }
  return result
}

function persistSQLState() {
  if (restoringSQLState) return
  const key = sqlStateKey()
  if (!key) return
  if (!sqlViewTabs.value.length) {
    localStorage.removeItem(key)
    return
  }
  const state: PersistedSQLState = {
    tabs: sqlViewTabs.value.map(tab => ({
      label: tab.label,
      result: trimPersistedResult(tab.result),
      activeResultTab: tab.activeResultTab,
      sqlHeight: tab.sqlHeight,
      pinnedResults: tab.pinnedResults,
      diffLeft: tab.diffLeft,
      diffRight: tab.diffRight,
      sql: sqlPanelRefs.value[tab.id]?.currentSQL?.() ?? (tab.result as any)?.sql ?? tab.initialSQL ?? '',
    })),
    activeIndex: Math.max(0, sqlViewTabs.value.findIndex(tab => tab.id === activeSubTab.value)),
  }
  try {
    localStorage.setItem(key, JSON.stringify(state))
  } catch {
    localStorage.removeItem(key)
  }
}

function restoreSQLState(activateTab = true) {
  const key = sqlStateKey()
  if (!key) return false
  let state: PersistedSQLState | null = null
  try {
    state = JSON.parse(localStorage.getItem(key) ?? 'null')
  } catch {
    state = null
  }
  if (!state?.tabs?.length) return false

  restoringSQLState = true
  sqlViewTabs.value = state.tabs.map(tab => {
    const id = `sql-${++sqlTabCounter}`
    return {
      id,
      label: tab.label || `SQL ${sqlTabCounter}`,
      result: tab.result,
      activeResultTab: tab.activeResultTab || 'query',
      sqlHeight: tab.sqlHeight || 260,
      pinnedResults: tab.pinnedResults || [],
      diffLeft: tab.diffLeft || '',
      diffRight: tab.diffRight || '',
      initialSQL: tab.sql || (tab.result as any)?.sql || '',
    }
  })
  const active = sqlViewTabs.value[Math.min(Math.max(state.activeIndex || 0, 0), sqlViewTabs.value.length - 1)]
  if (activateTab) {
    activeSubTab.value = active?.id ?? 'data'
  }
  setTimeout(() => {
    for (const tab of sqlViewTabs.value) {
      if (tab.initialSQL) sqlPanelRefs.value[tab.id]?.loadSQL(tab.initialSQL)
    }
    restoringSQLState = false
    persistSQLState()
  }, 100)
  return true
}

// Sync Schema ↔ Data Browser when switching sub-tabs
watch(activeSubTab, (tab) => {
  if (tab === 'schema' && selected.value) handleSchemaSelectTable({ db: selected.value.db, table: selected.value.table })
  else if (tab === 'data' && schemaSelected.value && !suppressSubTabTableSelect) handleSelectTable({ db: schemaSelected.value.db, table: schemaSelected.value.table })
  else if (tab === 'explorer') void ensureExplorerReady()
  emit('tab-selected', tab.startsWith('sql-') ? 'sql' : tab.startsWith('er-') ? 'er' : tab as DataSessionTab)
  persistSQLState()
})

watch(sqlViewTabs, persistSQLState, { deep: true })

watch(activeSubTab, (tab, previous) => {
  if (suppressSubTabGuard || previous !== 'data' || tab === 'data') return
  if (confirmDiscardPendingEdits(`switch to ${tab === 'schema' ? 'Schema' : tab === 'explorer' ? 'Explorer' : 'another tab'}`)) {
    if (activeTab.value) activeTab.value.hasUnsavedEdits = false
    return
  }
  suppressSubTabGuard = true
  activeSubTab.value = previous
  setTimeout(() => { suppressSubTabGuard = false }, 0)
})

// ── Diagram (ER) tabs ─────────────────────────────────────────────
interface ERViewTab { id: string; label: string; db: string }
const erViewTabs = ref<ERViewTab[]>([])
let erTabCounter = 0

function openErTab() {
  const id = `er-${++erTabCounter}`
  erViewTabs.value.push({
    id,
    label: erTabCounter === 1 ? 'Diagram' : `Diagram ${erTabCounter}`,
    db: selected.value?.db ?? props.initialDb ?? '',
  })
  activeSubTab.value = id
}

function closeErTab(id: string) {
  const idx = erViewTabs.value.findIndex(t => t.id === id)
  if (idx === -1) return
  erViewTabs.value.splice(idx, 1)
  if (activeSubTab.value === id) activeSubTab.value = erViewTabs.value[Math.max(0, idx - 1)]?.id ?? 'data'
}

// ── "+" menu (new SQL tab / new Diagram tab) ──────────────────────
const newTabMenuOpen = ref(false)
const newTabBtnRef = ref<HTMLElement | null>(null)
const newTabMenuRef = ref<HTMLElement | null>(null)

function toggleNewTabMenu() { newTabMenuOpen.value = !newTabMenuOpen.value }
function pickNewTab(kind: 'sql' | 'er') {
  newTabMenuOpen.value = false
  if (kind === 'sql') openSqlTab()
  else openErTab()
}
function onNewTabDocClick(e: MouseEvent) {
  if (!newTabMenuOpen.value) return
  const target = e.target as Node
  if (!newTabMenuRef.value?.contains(target) && !newTabBtnRef.value?.contains(target)) newTabMenuOpen.value = false
}
function onNewTabKeydown(e: KeyboardEvent) { if (e.key === 'Escape') newTabMenuOpen.value = false }
onMounted(() => {
  document.addEventListener('mousedown', onNewTabDocClick, true)
  document.addEventListener('keydown', onNewTabKeydown)
})
onBeforeUnmount(() => {
  document.removeEventListener('mousedown', onNewTabDocClick, true)
  document.removeEventListener('keydown', onNewTabKeydown)
})

function openSqlTab(preloadSQL?: string) {
  const id = `sql-${++sqlTabCounter}`
  sqlViewTabs.value.push({ id, label: `SQL ${sqlTabCounter}`, result: null, activeResultTab: 'query', sqlHeight: 260, pinnedResults: [], diffLeft: '', diffRight: '', initialSQL: preloadSQL ?? '' })
  activeSubTab.value = id
  if (preloadSQL) setTimeout(() => sqlPanelRefs.value[id]?.loadSQL(preloadSQL), 80)
}

function closeSqlTab(id: string) {
  const idx = sqlViewTabs.value.findIndex(t => t.id === id)
  if (idx === -1) return
  sqlViewTabs.value.splice(idx, 1); delete sqlPanelRefs.value[id]
  if (activeSubTab.value === id) activeSubTab.value = sqlViewTabs.value[Math.max(0, idx - 1)]?.id ?? 'data'
}

function onSQLResult(tabId: string, payload: SQLPanelPayload) {
  const tab = sqlViewTabs.value.find(t => t.id === tabId)
  if (tab) {
    tab.result = payload
    tab.activeResultTab = payload.kind as ResultKind
    tab.initialSQL = (payload as any).sql ?? tab.initialSQL
    persistSQLState()
  }
}
function clearTabResult(tabId: string) { const tab = sqlViewTabs.value.find(t => t.id === tabId); if (tab) tab.result = null }
function pinTabResult(tabId: string) {
  const tab = sqlViewTabs.value.find(t => t.id === tabId)
  if (!tab || !tab.result || tab.result.kind !== 'query') return
  const r = tab.result as any
  tab.pinnedResults.unshift({ id: crypto.randomUUID(), label: r.sql.slice(0, 40).replace(/\n/g, ' ').trim(), columns: [...r.columns], rows: [...r.rows] })
}
function useSQLInTab(tabId: string, sql: string) { sqlPanelRefs.value[tabId]?.loadSQL(sql) }

function openExplorerTab() {
  activeSubTab.value = 'explorer'
  void ensureExplorerReady()
}

function cleanSQLIdentifier(value: string) {
  const trimmed = value.trim()
  if ((trimmed.startsWith('"') && trimmed.endsWith('"')) || (trimmed.startsWith('`') && trimmed.endsWith('`'))) {
    return trimmed.slice(1, -1)
  }
  if (trimmed.startsWith('[') && trimmed.endsWith(']')) {
    return trimmed.slice(1, -1)
  }
  return trimmed
}

function splitQualifiedTableName(raw: string) {
  const parts: string[] = []
  let current = ''
  let quote: string | null = null
  for (let i = 0; i < raw.length; i += 1) {
    const ch = raw[i]
    if (!quote && (ch === '"' || ch === '`' || ch === '[')) {
      quote = ch === '[' ? ']' : ch
      current += ch
      continue
    }
    if (quote && ch === quote) {
      quote = null
      current += ch
      continue
    }
    if (!quote && ch === '.') {
      parts.push(cleanSQLIdentifier(current))
      current = ''
      continue
    }
    current += ch
  }
  if (current.trim()) parts.push(cleanSQLIdentifier(current))
  return parts.filter(Boolean)
}

function editableTargetForSQLResult(tab: SQLViewTab): SQLEditTarget | null {
  if (!tab.result || tab.result.kind !== 'query') return null
  const sql = ((tab.result as any).sql || '').replace(/--.*$/gm, ' ').replace(/\/\*[\s\S]*?\*\//g, ' ').trim()
  if (!/^select\b/i.test(sql)) return null
  if (/\b(join|union|intersect|except)\b/i.test(sql)) return null
  const fromMatch = sql.match(/\bfrom\s+((?:"[^"]+"|`[^`]+`|\[[^\]]+\]|[a-zA-Z_][\w$]*)(?:\s*\.\s*(?:"[^"]+"|`[^`]+`|\[[^\]]+\]|[a-zA-Z_][\w$]*)){0,2})/i)
  if (!fromMatch) return null
  const parts = splitQualifiedTableName(fromMatch[1].replace(/\s+/g, ''))
  if (!parts.length) return null
  const table = parts[parts.length - 1]
  const explicitDb = parts.length >= 2 ? parts[parts.length - 2] : ''
  // For PostgreSQL the namespace is the *schema* (e.g. "public"), NOT the connection's
  // database name. Only fall back to the database name for MySQL/MariaDB/MSSQL where
  // the namespace IS the database name.
  const isPostgres = activeConn.value?.driver === 'postgres'
  const dbFallback = isPostgres ? 'public' : (activeConn.value?.database ?? 'public')
  const db = explicitDb || (tab.result as any).schema || selected.value?.db || dbFallback
  return { db, table }
}

function exportSQLResult(tab: SQLViewTab) {
  const result = tab.result as any
  if (!result?.columns?.length) return
  let table = editableTargetForSQLResult(tab)?.table
  if (!table) {
    const input = window.prompt('Table name for the generated INSERT statements:', 'table_name')
    if (!input?.trim()) return
    table = input.trim()
  }
  sqlPanelRefs.value[tab.id]?.exportCurrentResult('sql', result.columns, result.rows, table)
}

async function editSQLResultRows(tab: SQLViewTab) {
  const target = editableTargetForSQLResult(tab)
  if (!target) {
    toast.error('Only simple single-table SELECT results can be edited inline')
    return
  }
  // Toggle: if already in edit mode for this tab, exit
  if (tab.sqlEditMode) {
    tab.sqlEditMode = false
    return
  }
  // Fetch PK column for the target table
  let pkCol = ''
  if (props.connId) {
    try {
      const cols = await fetchTableColumns(props.connId, target.db, target.table)
      const pk = cols?.find((c: any) => c.is_primary_key)
      pkCol = pk?.name ?? (cols?.[0]?.name ?? '')
    } catch { /* best effort */ }
  }
  tab.sqlEditMode = true
  tab.sqlEditPkColumn = pkCol
  tab.sqlEditTarget = target
}

async function handleSQLResultSaveRow(
  tab: SQLViewTab,
  payload: { rowIdx: number; pkValue: unknown; changes: Record<string, unknown> },
) {
  const target = tab.sqlEditTarget
  if (!target || !props.connId) return
  if (!tab.sqlEditPkColumn) {
    toast.error('Cannot save: no primary key column detected for this table')
    return
  }
  try {
    const body = { pk_column: tab.sqlEditPkColumn, pk_value: payload.pkValue, updates: payload.changes }
    await axios.put(
      `/api/connections/${props.connId}/schema/${target.db}/tables/${target.table}/rows`,
      body,
    )
    if (tab.result?.kind === 'query') {
      const result = tab.result
      const rows = result.rows.map((row, rowIdx) => {
        if (rowIdx !== payload.rowIdx) return row
        return result.columns.map((column, colIdx) =>
          Object.prototype.hasOwnProperty.call(payload.changes, column)
            ? payload.changes[column]
            : row[colIdx],
        )
      })
      tab.result = { ...result, rows }
    }
    toast.success('Row updated')
  } catch (e) {
    toast.error(rowSaveError(e, 'Save edited row', 'Update failed', payload.changes))
  }
}

function analyzeTabResultWithAI(tabId: string) {
  const tab = sqlViewTabs.value.find(t => t.id === tabId)
  if (!tab || !tab.result || tab.result.kind !== 'query' || !props.connId) return
  const result = tab.result as any
  pendingAIAnalytics.value = {
    connId: props.connId,
    title: tab.label,
    question: 'Summarize the biggest takeaway from this query result and suggest follow-up questions.',
    sql: result.sql || '',
    source: 'query_result',
  }
  router.push({ name: 'ai-analytics' })
}

const resizingTabId = ref<string | null>(null)
const resizeStart = ref({ y: 0, h: 0 })
function onSqlResizeStart(e: MouseEvent, tabId: string) {
  resizingTabId.value = tabId
  const tab = sqlViewTabs.value.find(t => t.id === tabId)
  resizeStart.value = { y: e.clientY, h: tab?.sqlHeight ?? 260 }
  window.addEventListener('mousemove', onSqlResizeMove)
  window.addEventListener('mouseup', onSqlResizeEnd)
}
function onSqlResizeMove(e: MouseEvent) {
  if (!resizingTabId.value) return
  const tab = sqlViewTabs.value.find(t => t.id === resizingTabId.value)
  if (tab) { const delta = resizeStart.value.y - e.clientY; tab.sqlHeight = Math.max(140, Math.min(700, resizeStart.value.h + delta)) }
}
function onSqlResizeEnd() { resizingTabId.value = null; window.removeEventListener('mousemove', onSqlResizeMove); window.removeEventListener('mouseup', onSqlResizeEnd) }
onBeforeUnmount(() => {
  persistSQLState()
  window.removeEventListener('mousemove', onSqlResizeMove)
  window.removeEventListener('mouseup', onSqlResizeEnd)
  window.removeEventListener('beforeunload', handleBeforeUnload)
})

// Column profiler
const profilerShow = ref(false)

function openSchemaTableInSQL(table: string) { openSqlTab(`SELECT *\nFROM ${table}\nLIMIT 100;`) }

// Open with initial SQL if provided; restore last selected table
onMounted(() => {
  window.addEventListener('beforeunload', handleBeforeUnload)
  if (props.initialDb && props.initialTable) {
    if (props.initialTab === 'schema') {
      handleSchemaSelectTable({ db: props.initialDb, table: props.initialTable })
    } else {
      handleSelectTable({ db: props.initialDb, table: props.initialTable })
    }
  }
  if (props.initialSQL) {
    openSqlTab(props.initialSQL)
  } else if (props.initialTab === 'sql') {
    if (!restoreSQLState()) openSqlTab()
  } else if (props.initialTab === 'er') {
    restoreSQLState(false)
    openErTab()
  } else if (props.initialTab) {
    restoreSQLState(false)
    activeSubTab.value = props.initialTab
    if (props.initialTab === 'explorer') void ensureExplorerReady()
  } else if (restoreSQLState()) {
    return
  }
})

function handleBeforeUnload(event: BeforeUnloadEvent) {
  persistSQLState()
  if (!tableTabs.value.some(t => t.hasUnsavedEdits)) return
  event.preventDefault()
  event.returnValue = ''
}

function driverColor(d: string) { return ({ postgres: '#336791', mysql: '#f29111', mariadb: '#c0392b', mssql: '#cc2927' } as Record<string,string>)[d] ?? '#555' }
function driverLabel(d: string) { return ({ postgres: 'PG', mysql: 'MY', mariadb: 'MB', mssql: 'MS' } as Record<string,string>)[d] ?? '??' }
</script>

<template>
  <div style="display:flex;flex-direction:column;width:100%;height:100%;min-height:0;overflow:hidden">

    <!-- Sub-tab bar -->
    <div class="sp-toolbar">
      <div class="sp-tabs">
        <button class="sp-tab" :class="{ 'sp-tab--active': activeSubTab === 'data' }" @click="activeSubTab = 'data'">
          <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/></svg>
          Browse
        </button>
        <button class="sp-tab" :class="{ 'sp-tab--active': activeSubTab === 'explorer' }" @click="openExplorerTab">
          <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M2 3h6a4 4 0 0 1 4 4v14a3 3 0 0 0-3-3H2z"/><path d="M22 3h-6a4 4 0 0 0-4 4v14a3 3 0 0 1 3-3h7z"/></svg>
          Explorer
        </button>
        <button class="sp-tab" :class="{ 'sp-tab--active': activeSubTab === 'schema' }" @click="activeSubTab = 'schema'">
          <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><polygon points="12 2 2 7 12 12 22 7 12 2"/><polyline points="2 17 12 22 22 17"/><polyline points="2 12 12 17 22 12"/></svg>
          Schema
        </button>
        <button
          v-for="tab in sqlViewTabs" :key="tab.id"
          class="sp-tab"
          :class="{ 'sp-tab--active': activeSubTab === tab.id }"
          @click="activeSubTab = tab.id"
        >
          <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><polyline points="16 18 22 12 16 6"/><polyline points="8 6 2 12 8 18"/></svg>
          {{ tab.label }}
          <span class="sp-tab__close" @click.stop="closeSqlTab(tab.id)">×</span>
        </button>
        <button
          v-for="tab in erViewTabs" :key="tab.id"
          class="sp-tab"
          :class="{ 'sp-tab--active': activeSubTab === tab.id }"
          @click="activeSubTab = tab.id"
        >
          <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><rect x="3" y="3" width="7" height="7" rx="1"/><rect x="14" y="14" width="7" height="7" rx="1"/><path d="M10 6.5h2.5a1.5 1.5 0 0 1 1.5 1.5v6.5"/></svg>
          {{ tab.label }}
          <span class="sp-tab__close" @click.stop="closeErTab(tab.id)">×</span>
        </button>
      </div>

      <!-- New-tab menu: + → SQL query / ER Diagram -->
      <div class="sp-new-wrap">
        <button ref="newTabBtnRef" class="sp-tab-new" title="New tab" @click="toggleNewTabMenu">
          <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round"><line x1="12" y1="5" x2="12" y2="19"/><line x1="5" y1="12" x2="19" y2="12"/></svg>
        </button>
        <div v-if="newTabMenuOpen" ref="newTabMenuRef" class="sp-new-menu">
          <button class="sp-new-menu__item" @click="pickNewTab('sql')">
            <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><polyline points="16 18 22 12 16 6"/><polyline points="8 6 2 12 8 18"/></svg>
            <span>
              <span class="sp-new-menu__label">SQL</span>
              <span class="sp-new-menu__hint">Query editor</span>
            </span>
          </button>
          <button class="sp-new-menu__item" @click="pickNewTab('er')">
            <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><rect x="3" y="3" width="7" height="7" rx="1"/><rect x="14" y="14" width="7" height="7" rx="1"/><path d="M10 6.5h2.5a1.5 1.5 0 0 1 1.5 1.5v6.5"/></svg>
            <span>
              <span class="sp-new-menu__label">Diagram</span>
              <span class="sp-new-menu__hint">ER diagram of this database</span>
            </span>
          </button>
        </div>
      </div>
      <button
        v-if="activeSubTab === 'data' || activeSubTab === 'schema'"
        class="sp-sidebar-toggle"
        :title="sidebarVisible ? 'Hide sidebar' : 'Show sidebar'"
        @click="sidebarVisible = !sidebarVisible"
      >
        <svg v-if="sidebarVisible" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="3" width="18" height="18" rx="2"/><line x1="9" y1="3" x2="9" y2="21"/></svg>
        <svg v-else width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="3" width="18" height="18" rx="2"/><line x1="9" y1="3" x2="9" y2="21"/></svg>
      </button>
    </div>

    <!-- No connection -->
    <div v-if="!activeConn" class="sp-no-conn">
      <svg width="36" height="36" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" style="color:var(--text-secondary);opacity:0.5"><path d="M18.36 6.64a9 9 0 1 1-12.73 0"/><line x1="12" y1="2" x2="12" y2="12"/></svg>
      <p style="font-size:13px;color:var(--text-secondary);margin:0;font-weight:500">No connection selected</p>
      <p style="font-size:12px;color:var(--text-muted);margin:0">Pick a connection from the session tabs above, or click <strong>+ DB</strong> to add one.</p>
    </div>

    <!-- DATA BROWSER -->
    <div v-else-if="!supportsRelationalSchema" v-show="activeSubTab === 'data' || activeSubTab === 'schema' || activeSubTab === 'explorer'" class="empty-state" style="flex:1">
      This connection does not expose relational schema here. Use the matching cache or messaging page for this connection.
    </div>

    <div v-else v-show="activeSubTab === 'data'" style="display:flex;flex:1;min-height:0;overflow:hidden">
      <div v-show="sidebarVisible" class="sidebar-panel">
        <div class="panel-header">
          <span style="overflow:hidden;text-overflow:ellipsis;white-space:nowrap">{{ activeConn.name }}</span>
          <span class="driver-badge" :style="{ background: driverColor(activeConn.driver) }">{{ driverLabel(activeConn.driver) }}</span>
        </div>
        <SchemaTree :connId="connId" :active="active" :refresh-key="schemaTreeRefreshKey" :selected-table="activeTab ? `${activeTab.db}.${activeTab.table}` : undefined" @select-table="handleSelectTable" />
      </div>
      <div style="flex:1;min-width:0;display:flex;flex-direction:column;overflow:hidden">
        <!-- Table tabs bar -->
        <div v-if="tableTabs.length > 0" class="table-tab-bar">
          <button
            v-for="tab in tableTabs"
            :key="tab.id"
            class="table-tab-btn"
            :class="{ 'table-tab-btn--active': tab.id === activeTableTabId }"
            @click="activeTableTabId = tab.id"
          >
            <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/></svg>
            <span class="table-tab-btn__name">{{ tab.table }}</span>
            <span v-if="tab.hasUnsavedEdits" class="table-tab-btn__dirty" title="Unsaved edits">●</span>
            <span class="table-tab-btn__close" @click.stop="closeTableTab(tab.id)" title="Close tab">×</span>
          </button>
        </div>
        <div class="browse-toolbar">
          <template v-if="activeTab">
            <div class="browse-toolbar__info">
              <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" style="color:var(--brand);flex-shrink:0"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/></svg>
              <span class="browse-toolbar__title">{{ activeTab.db }}.{{ activeTab.table }}</span>
              <span v-if="activeTab.totalRows" class="browse-toolbar__meta">{{ activeTab.totalRows.toLocaleString() }}</span>
            </div>
            <div class="browse-toolbar__filter">
              <button class="filter-mode-btn" :class="{ 'filter-mode-btn--sql': activeTab.filterMode === 'sql' }" @click="toggleFilterMode" :title="activeTab.filterMode === 'search' ? 'Switch to SQL WHERE filter' : 'Switch to value search'">{{ activeTab.filterMode === 'search' ? 'Search' : 'WHERE' }}</button>
              <input v-model="activeTab.whereInput" class="filter-inline-input" :class="{ 'filter-inline-input--active': activeTab.whereClause }" :placeholder="activeTab.filterMode === 'search' ? 'Search all columns…' : 'id = 1 OR name LIKE \'%x%\''" @keydown.enter="applyFilter" />
              <button v-if="activeTab.whereClause" class="filter-clear-btn" @click="clearFilter" title="Clear filter">✕</button>
              <span v-if="activeTab.filterError" class="filter-inline-error" :title="activeTab.filterError">!</span>
            </div>
            <div class="browse-toolbar__actions">
              <button class="base-btn base-btn--ghost base-btn--sm" @click="handleRefreshData" title="Refresh">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><polyline points="23 4 23 10 17 10"/><path d="M20.49 15a9 9 0 1 1-.08-4.43"/></svg>
              </button>
              <button class="base-btn base-btn--ghost base-btn--sm" :disabled="!activeTab.columns.length || activeTab.loading" @click="handleAddDataRow" title="Add row">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round"><line x1="12" y1="5" x2="12" y2="19"/><line x1="5" y1="12" x2="19" y2="12"/></svg>
              </button>
              <button class="base-btn base-btn--sm" :class="activeTab.editMode ? 'base-btn--primary' : 'base-btn--ghost'" @click="handleToggleEditMode">{{ activeTab.editMode ? 'Editing' : 'Edit' }}</button>
              <button class="base-btn base-btn--ghost base-btn--sm" @click="openImport">Import</button>
              <label v-if="activeTab.totalRows > activeTab.rows.length" class="export-all-toggle" title="Export all rows matching the current filter/sort, not just this page (capped at 20,000 rows)">
                <input type="checkbox" v-model="exportAllRows" />
                All rows
              </label>
              <button class="base-btn base-btn--ghost base-btn--sm" @click="exportCsv" :disabled="(!exportAllRows && !activeTab.rows.length) || exportingAll">{{ exportingAll ? '…' : 'CSV' }}</button>
              <button class="base-btn base-btn--ghost base-btn--sm" @click="exportJson" :disabled="(!exportAllRows && !activeTab.rows.length) || exportingAll">{{ exportingAll ? '…' : 'JSON' }}</button>
              <button class="base-btn base-btn--ghost base-btn--sm" @click="exportExcel" :disabled="(!exportAllRows && !activeTab.rows.length) || exportingAll" title="Export to Excel (.xlsx)">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" style="margin-right:3px"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><polyline points="14 2 14 8 20 8"/><line x1="12" y1="18" x2="12" y2="12"/><polyline points="9 15 12 18 15 15"/></svg>{{ exportingAll ? '…' : 'Excel' }}
              </button>
              <button class="base-btn base-btn--ghost base-btn--sm" @click="exportSql" :disabled="(!exportAllRows && !activeTab.rows.length) || exportingAll" title="Export as SQL (INSERT statements)">{{ exportingAll ? '…' : 'SQL' }}</button>
              <button class="base-btn base-btn--ghost base-btn--sm" :disabled="!activeTab.columns.length" @click="profilerShow=true" title="Profile columns">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><line x1="18" y1="20" x2="18" y2="10"/><line x1="12" y1="20" x2="12" y2="4"/><line x1="6" y1="20" x2="6" y2="14"/></svg>
              </button>
            </div>
          </template>
          <span v-else class="browse-toolbar__empty">Select a table to browse data</span>
        </div>
        <!-- SQL panel above the data grid: edit + run the query that feeds the table below -->
        <div v-if="activeTab" class="browse-sql">
          <div class="browse-sql__bar">
            <button class="browse-sql__toggle" @click="browseSqlVisible = !browseSqlVisible" :title="browseSqlVisible ? 'Hide SQL editor' : 'Show SQL editor'">
              <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" :style="{ transform: browseSqlVisible ? 'rotate(90deg)' : 'none', transition: 'transform .15s' }"><polyline points="9 18 15 12 9 6"/></svg>
              SQL
            </button>
            <span v-if="activeTab.sqlMode" class="browse-sql__badge" title="The grid below shows this query's result. Reset to return to normal table browsing.">query result</span>
            <span v-if="activeTab.sqlError" class="browse-sql__error-inline" :title="activeTab.sqlError">{{ activeTab.sqlError }}</span>
            <div style="flex:1"/>
            <span class="browse-sql__hint">Ctrl+Enter</span>
            <button v-if="activeTab.sqlMode" class="base-btn base-btn--ghost base-btn--sm" @click="resetBrowseSQL" title="Back to normal table browsing">Reset</button>
            <button class="base-btn base-btn--primary base-btn--sm" :disabled="activeTab.sqlRunning" @click="runBrowseSQL()">
              <svg v-if="!activeTab.sqlRunning" width="10" height="10" viewBox="0 0 24 24" fill="currentColor" stroke="none"><polygon points="5 3 19 12 5 21 5 3"/></svg>
              {{ activeTab.sqlRunning ? 'Running…' : 'Run' }}
            </button>
          </div>
          <div v-show="browseSqlVisible" class="browse-sql__editor">
            <QueryEditor
              :ref="(el: any) => { if (!activeTab) return; if (el) browseSqlEditorRefs[activeTab.id] = el; else delete browseSqlEditorRefs[activeTab.id] }"
              v-model="activeTab.sqlText"
              :dark-mode="darkMode"
              @run="runBrowseSQL"
            />
          </div>
        </div>
        <div style="flex:1;min-height:0;overflow:hidden;display:flex;flex-direction:column;position:relative">
          <template v-for="tab in tableTabs" :key="tab.id">
            <DataTable
              v-show="tab.id === activeTableTabId"
              :ref="(el: any) => { if (el) dataTableRefs[tab.id] = el; else delete dataTableRefs[tab.id] }"
              :columns="tab.columns" :rows="tab.rows" :loading="tab.loading"
              :page="tab.page" :page-size="tab.pageSize" :total-rows="tab.totalRows"
              :editable="tab.editMode" :addable="true" :pk-column="tab.pkColumn"
              :column-types="columnTypeMap(tab)"
              @page-change="handlePageChange" @page-size-change="handlePageSizeChange"
              @sort="handleSort" @save-row="handleSaveRow" @save-all-rows="handleSaveAllRows"
              @delete-row="handleDeleteRow" @add-row="handleAddRow"
              @dirty-change="tab.hasUnsavedEdits = $event"
            />
          </template>
          <div v-if="!activeTab" class="empty-state">
            <svg width="32" height="32" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" style="color:var(--text-muted)"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/></svg>
            Select a table from the left to browse its data.
          </div>
        </div>
      </div>
    </div>

    <!-- SCHEMA -->
    <div v-if="activeConn && supportsRelationalSchema" v-show="activeSubTab === 'schema'" style="display:flex;flex:1;min-height:0;overflow:hidden">
      <div v-show="sidebarVisible" class="sidebar-panel">
        <div class="panel-header">
          <span style="overflow:hidden;text-overflow:ellipsis;white-space:nowrap">{{ activeConn.name }}</span>
          <span class="driver-badge" :style="{ background: driverColor(activeConn.driver) }">{{ driverLabel(activeConn.driver) }}</span>
        </div>
        <SchemaTree :connId="connId" :active="active" :refresh-key="schemaTreeRefreshKey" :selected-table="schemaSelected ? `${schemaSelected.db}.${schemaSelected.table}` : undefined" @select-table="handleSchemaSelectTable" />
      </div>
      <div style="flex:1;min-width:0;display:flex;flex-direction:column;overflow:hidden">
        <div style="padding:10px 16px;border-bottom:1px solid var(--border);background:var(--bg-surface);display:flex;align-items:center;gap:10px;flex-shrink:0;min-height:40px">
          <template v-if="schemaSelected">
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" style="color:var(--brand)"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/></svg>
            <span style="font-size:13px;font-weight:600;color:var(--text-primary)">{{ schemaSelected.db }}.{{ schemaSelected.table }}</span>
            <span class="schema-type-badge">{{ schemaSelected.type }}</span>
            <div style="flex:1"/>
            <button class="base-btn base-btn--ghost base-btn--sm" @click="handleSelectTable({ db: schemaSelected.db, table: schemaSelected.table }); activeSubTab = 'data'">
              <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/></svg>
              Browse Data
            </button>
            <button class="base-btn base-btn--ghost base-btn--sm" @click="openSchemaTableInSQL(schemaSelected!.table)">
              <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><polyline points="16 18 22 12 16 6"/><polyline points="8 6 2 12 8 18"/></svg>
              Query
            </button>
          </template>
          <span v-else style="font-size:13px;color:var(--text-muted)">Select a table to inspect its schema</span>
        </div>
        <div v-if="schemaSelected" style="padding:6px 16px;border-bottom:1px solid var(--border);background:var(--bg-surface);display:flex;align-items:center;gap:8px;flex-shrink:0">
          <span style="font-size:11px;font-weight:600;text-transform:uppercase;letter-spacing:0.4px;color:var(--text-muted)">Columns</span>
          <span class="schema-type-badge">{{ schemaColumns.length }}</span>
        </div>
        <div v-if="schemaSelected" style="flex:1;overflow:hidden">
          <DataTable :columns="['Name','Type','Nullable','PK','Default']" :rows="schemaColumnRows" :loading="schemaLoadingCols" :show-row-numbers="false" />
        </div>
        <div v-else class="empty-state">
          <svg width="32" height="32" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" style="color:var(--text-muted)"><polygon points="12 2 2 7 12 12 22 7 12 2"/><polyline points="2 17 12 22 22 17"/><polyline points="2 12 12 17 22 12"/></svg>
          Select a table from the left to inspect its columns.
        </div>
      </div>
    </div>

    <!-- EXPLORER (Full Schema Metadata) -->
    <div v-if="activeConn && supportsRelationalSchema" v-show="activeSubTab === 'explorer'" class="explorer-view">
      <div class="explorer-sidebar">
        <div class="explorer-sidebar__head">
          <select v-model="activeDatabase" class="explorer-db-select" :disabled="!databases.length">
            <option value="" disabled>Select database…</option>
            <option v-for="database in databases" :key="database.name" :value="database.name">{{ database.name }}</option>
          </select>
        </div>
        <div v-if="loadingSchema" class="explorer-empty">Loading…</div>
        <div v-else-if="!activeDatabase" class="explorer-empty">Choose a database</div>
        <SchemaExplorerTree
          v-else
          :catalog="metadata"
          :selected-key="selectedObjectKey"
          @select-object="selectSchemaObject"
        />
      </div>

      <div class="explorer-detail">
        <div v-if="detailLoading" class="explorer-empty">Loading object detail…</div>
        <div v-else-if="!objectDetail" class="explorer-empty">
          <svg width="36" height="36" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.2" stroke-linecap="round" style="opacity:0.3"><path d="M2 3h6a4 4 0 0 1 4 4v14a3 3 0 0 0-3-3H2z"/><path d="M22 3h-6a4 4 0 0 0-4 4v14a3 3 0 0 1 3-3h7z"/></svg>
          <p>Select an object to view details</p>
        </div>
        <template v-else>
          <div class="explorer-hero">
            <div class="explorer-hero__kicker">{{ objectDetail.type }}</div>
            <div class="explorer-hero__title">{{ objectDetail.name }}</div>
            <div class="explorer-hero__sub">{{ objectDetail.database }}</div>
          </div>

          <div class="explorer-panels">
            <div class="explorer-panel">
              <div class="explorer-panel__header">
                <span>Properties</span>
                <span class="explorer-panel__count">{{ rowsForProperties(objectDetail.properties).length }}</span>
              </div>
              <div class="ex-table-scroll">
                <table class="ex-table">
                  <thead>
                    <tr><th>Property</th><th>Value</th></tr>
                  </thead>
                  <tbody>
                    <tr v-for="(row, i) in rowsForProperties(objectDetail.properties)" :key="i">
                      <td class="ex-table__key">{{ row[0] }}</td>
                      <td>{{ row[1] }}</td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </div>
            <div v-if="objectDetail.enum_values?.length" class="explorer-panel">
              <div class="explorer-panel__header">
                <span>Enum Values</span>
                <span class="explorer-panel__count">{{ objectDetail.enum_values.length }}</span>
              </div>
              <div class="ex-table-scroll">
                <table class="ex-table">
                  <thead><tr><th>Value</th></tr></thead>
                  <tbody>
                    <tr v-for="(value, i) in objectDetail.enum_values" :key="i">
                      <td><code class="ex-code-inline">{{ value }}</code></td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </div>
          </div>

          <div class="explorer-panel explorer-panel--code">
            <div class="explorer-panel__header explorer-panel__header--with-action">
              <span>DDL</span>
              <button
                v-if="objectDetail.ddl"
                class="explorer-copy-btn"
                @click="copyDDL(objectDetail.ddl)"
                :title="copiedDDL ? 'Copied!' : 'Copy DDL'"
              >
                <svg v-if="!copiedDDL" width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="9" y="9" width="13" height="13" rx="2" ry="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg>
                <svg v-else width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round"><polyline points="20 6 9 17 4 12"/></svg>
                {{ copiedDDL ? 'Copied' : 'Copy' }}
              </button>
            </div>
            <pre class="explorer-code">{{ objectDetail.ddl || '-- definition unavailable' }}</pre>
          </div>

          <div v-if="objectDetail.routine" class="explorer-panel">
            <div class="explorer-panel__header">Routine</div>
            <div class="ex-table-scroll">
              <table class="ex-table">
                <thead><tr><th>Field</th><th>Value</th></tr></thead>
                <tbody>
                  <tr><td class="ex-table__key">Type</td><td>{{ objectDetail.routine.routine_type }}</td></tr>
                  <tr><td class="ex-table__key">Identity</td><td>{{ objectDetail.routine.identity }}</td></tr>
                  <tr><td class="ex-table__key">Return Type</td><td>{{ objectDetail.routine.return_type || '—' }}</td></tr>
                </tbody>
              </table>
            </div>
          </div>

          <div v-if="objectDetail.columns?.length" class="explorer-panel">
            <div class="explorer-panel__header">
              <span>Columns</span>
              <span class="explorer-panel__count">{{ objectDetail.columns.length }}</span>
            </div>
            <div class="ex-table-scroll">
              <table class="ex-table ex-table--cols">
                <thead>
                  <tr>
                    <th>Name</th><th>Type</th><th>Nullable</th><th>PK</th><th>Default</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(col, i) in objectDetail.columns" :key="i">
                    <td class="ex-table__key">{{ col.name }}</td>
                    <td><code class="ex-code-inline">{{ col.data_type }}</code></td>
                    <td>
                      <span class="ex-pill" :class="col.is_nullable ? 'ex-pill--muted' : 'ex-pill--solid'">
                        {{ col.is_nullable ? 'YES' : 'NO' }}
                      </span>
                    </td>
                    <td>
                      <span v-if="col.is_primary_key" class="ex-pill ex-pill--brand">PK</span>
                      <span v-else class="ex-table__dim">—</span>
                    </td>
                    <td><code v-if="col.default_value" class="ex-code-inline">{{ col.default_value }}</code><span v-else class="ex-table__dim">—</span></td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>

          <div v-if="objectDetail.indexes?.length" class="explorer-panel">
            <div class="explorer-panel__header">
              <span>Indexes</span>
              <span class="explorer-panel__count">{{ objectDetail.indexes.length }}</span>
            </div>
            <div class="ex-table-scroll">
              <table class="ex-table">
                <thead>
                  <tr>
                    <th>Name</th><th>Table</th><th>Method</th><th>Unique</th><th>Primary</th><th>Columns</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(idx, i) in objectDetail.indexes" :key="i">
                    <td class="ex-table__key">{{ idx.name }}</td>
                    <td>{{ idx.table_name }}</td>
                    <td><code class="ex-code-inline">{{ idx.method }}</code></td>
                    <td><span v-if="idx.is_unique" class="ex-pill ex-pill--solid">YES</span><span v-else class="ex-table__dim">—</span></td>
                    <td><span v-if="idx.is_primary" class="ex-pill ex-pill--brand">PK</span><span v-else class="ex-table__dim">—</span></td>
                    <td><code class="ex-code-inline">{{ (idx.columns ?? []).join(', ') || '—' }}</code></td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>

          <div v-if="objectDetail.constraints?.length" class="explorer-panel">
            <div class="explorer-panel__header">
              <span>Constraints</span>
              <span class="explorer-panel__count">{{ objectDetail.constraints.length }}</span>
            </div>
            <div class="ex-table-scroll">
              <table class="ex-table">
                <thead>
                  <tr>
                    <th>Name</th><th>Type</th><th>Columns</th><th>References</th><th>Definition</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(c, i) in objectDetail.constraints" :key="i">
                    <td class="ex-table__key">{{ c.name }}</td>
                    <td><span class="ex-pill ex-pill--muted">{{ c.constraint_type }}</span></td>
                    <td><code class="ex-code-inline">{{ (c.columns ?? []).join(', ') || '—' }}</code></td>
                    <td>{{ c.referenced_table || '—' }}</td>
                    <td><code class="ex-code-inline ex-code-inline--def">{{ c.definition || '—' }}</code></td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>

          <div v-if="objectDetail.triggers?.length" class="explorer-panel">
            <div class="explorer-panel__header">
              <span>Triggers</span>
              <span class="explorer-panel__count">{{ objectDetail.triggers.length }}</span>
            </div>
            <div class="ex-table-scroll">
              <table class="ex-table">
                <thead><tr><th>Name</th><th>Table</th><th>Timing</th><th>Events</th></tr></thead>
                <tbody>
                  <tr v-for="(t, i) in objectDetail.triggers" :key="i">
                    <td class="ex-table__key">{{ t.name }}</td>
                    <td>{{ t.table_name }}</td>
                    <td><span class="ex-pill ex-pill--muted">{{ t.timing }}</span></td>
                    <td><code class="ex-code-inline">{{ t.events }}</code></td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>

          <div v-if="objectDetail.sequences?.length" class="explorer-panel">
            <div class="explorer-panel__header">
              <span>Sequences</span>
              <span class="explorer-panel__count">{{ objectDetail.sequences.length }}</span>
            </div>
            <div class="ex-table-scroll">
              <table class="ex-table">
                <thead><tr><th>Name</th><th>Start</th><th>Increment</th><th>Cache</th><th>Cycle</th><th>Owned By</th></tr></thead>
                <tbody>
                  <tr v-for="(s, i) in objectDetail.sequences" :key="i">
                    <td class="ex-table__key">{{ s.name }}</td>
                    <td>{{ s.start_value }}</td>
                    <td>{{ s.increment_by }}</td>
                    <td>{{ s.cache_size }}</td>
                    <td><span v-if="s.cycle" class="ex-pill ex-pill--solid">YES</span><span v-else class="ex-table__dim">—</span></td>
                    <td>{{ s.owned_by || '—' }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>
        </template>
      </div>
    </div>

    <!-- SQL TABS -->
    <template v-if="activeConn">
      <div v-for="tab in sqlViewTabs" :key="tab.id" v-show="activeSubTab === tab.id" style="display:flex;flex:1;min-height:0;flex-direction:column;overflow:hidden">
        <!-- Result area -->
        <div style="flex:1;min-height:0;overflow:hidden;display:flex;flex-direction:column">
          <div v-if="tab.result" class="res-tabs">
            <button class="res-tab" :class="{'res-tab--active':tab.activeResultTab==='query'}" :disabled="tab.result.kind!=='query'&&tab.result.kind!=='stream'" @click="tab.activeResultTab='query'">
              <svg width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M3 9h18M9 21V9"/></svg>
              Results<span v-if="tab.result.kind==='query'" class="res-tab__badge">{{ (tab.result as any).row_count }}</span>
            </button>
            <button class="res-tab" :class="{'res-tab--active':tab.activeResultTab==='explain'}" :disabled="tab.result.kind!=='explain'" @click="tab.activeResultTab='explain'">Explain</button>
            <button class="res-tab" :class="{'res-tab--active':tab.activeResultTab==='history'}" :disabled="tab.result.kind!=='history'" @click="tab.activeResultTab='history'">
              History<span v-if="tab.result.kind==='history'" class="res-tab__badge">{{ (tab.result as any).items?.length }}</span>
            </button>
            <button class="res-tab" :class="{'res-tab--active':tab.activeResultTab==='saved'}" :disabled="tab.result.kind!=='saved'" @click="tab.activeResultTab='saved'">
              Saved<span v-if="tab.result.kind==='saved'" class="res-tab__badge">{{ (tab.result as any).queries?.length }}</span>
            </button>
            <button class="res-tab" :class="{'res-tab--active':tab.activeResultTab==='script'}" :disabled="tab.result.kind!=='script'" @click="tab.activeResultTab='script'">
              Script<span v-if="tab.result.kind==='script'" class="res-tab__badge">{{ (tab.result as any).results?.length }}</span>
            </button>
            <button class="res-tab" :class="{'res-tab--active':tab.activeResultTab==='chart'}" :disabled="tab.result.kind!=='query'" @click="tab.activeResultTab='chart'">Chart</button>
            <div style="flex:1"/>
            <template v-if="tab.result.kind==='query'">
              <span class="res-meta">
                {{ (tab.result as any).duration_ms }}ms ·
                <template v-if="(tab.result as any).columns?.length">{{ (tab.result as any).row_count }} rows</template>
                <template v-else>{{ (tab.result as any).affected_rows }} affected</template>
              </span>
              <button class="base-btn base-btn--ghost base-btn--xs" @click="sqlPanelRefs[tab.id]?.exportCurrentResult('csv',(tab.result as any).columns,(tab.result as any).rows)">CSV</button>
              <button class="base-btn base-btn--ghost base-btn--xs" @click="sqlPanelRefs[tab.id]?.exportCurrentResult('json',(tab.result as any).columns,(tab.result as any).rows)">JSON</button>
              <button class="base-btn base-btn--ghost base-btn--xs" title="Export to Excel (.xlsx)" @click="sqlPanelRefs[tab.id]?.exportCurrentResult('excel',(tab.result as any).columns,(tab.result as any).rows)">
                <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" style="margin-right:2px"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><polyline points="14 2 14 8 20 8"/><line x1="12" y1="18" x2="12" y2="12"/><polyline points="9 15 12 18 15 15"/></svg>Excel
              </button>
              <button class="base-btn base-btn--ghost base-btn--xs" title="Export as SQL (INSERT statements)" @click="exportSQLResult(tab)">SQL</button>
              <button
                class="base-btn base-btn--xs"
                :class="tab.sqlEditMode ? 'base-btn--primary' : 'base-btn--ghost'"
                :disabled="!editableTargetForSQLResult(tab)"
                @click="editSQLResultRows(tab)"
                :title="tab.sqlEditMode ? 'Exit edit mode' : 'Edit rows inline — double-click a cell to edit'"
              >
                {{ tab.sqlEditMode ? 'Editing…' : 'Edit Rows' }}
              </button>
              <button class="base-btn base-btn--ghost base-btn--xs" @click="analyzeTabResultWithAI(tab.id)" title="Analyze this query result with AI">Analyze with AI</button>
              <button class="base-btn base-btn--ghost base-btn--xs" @click="pinTabResult(tab.id)" title="Pin">Pin</button>
            </template>
            <button class="base-btn base-btn--ghost base-btn--sm" @click="clearTabResult(tab.id)">
              <svg width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><line x1="18" y1="6" x2="6" y2="18"/><line x1="6" y1="6" x2="18" y2="18"/></svg> Clear
            </button>
          </div>
          <div v-if="tab.result" style="flex:1;min-height:0;overflow:hidden;display:flex;flex-direction:column">
            <div v-if="tab.result.kind==='error'" class="res-error">
              <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" style="flex-shrink:0;color:var(--danger)"><circle cx="12" cy="12" r="10"/><line x1="12" y1="8" x2="12" y2="12"/></svg>
              {{ (tab.result as any).error }}
              <PermissionDeniedHint :error="(tab.result as any).error" />
            </div>
            <template v-else-if="(tab.result.kind==='query'||tab.result.kind==='stream')&&tab.activeResultTab!=='chart'">
              <div v-if="!(tab.result as any).columns?.length" class="res-ok">
                <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" style="color:var(--success);flex-shrink:0"><polyline points="20 6 9 17 4 12"/></svg>
                Query OK
                <span v-if="(tab.result as any).affected_rows > 0" style="color:var(--text-muted)">· {{ (tab.result as any).affected_rows }} row{{ (tab.result as any).affected_rows === 1 ? '' : 's' }} affected</span>
                <span v-else style="color:var(--text-muted)">· 0 rows affected</span>
              </div>
              <VirtualTable
                v-else
                :ref="(el: any) => { if (el) sqlVTableRefs[tab.id] = el; else delete sqlVTableRefs[tab.id] }"
                :columns="(tab.result as any).columns"
                :rows="(tab.result as any).rows"
                :selectable="true"
                :editable="tab.sqlEditMode ?? false"
                :pk-column="tab.sqlEditPkColumn ?? ''"
                @save-row="handleSQLResultSaveRow(tab, $event)"
                @dirty-change="(n: number) => tab.sqlDirtyCount = n"
              />
            </template>
            <template v-else-if="tab.result.kind==='query'&&tab.activeResultTab==='chart'">
              <div style="flex:1;min-height:0;padding:12px;overflow:hidden;display:flex;flex-direction:column">
                <ResultChart :columns="(tab.result as any).columns" :rows="(tab.result as any).rows" />
              </div>
            </template>
            <template v-else-if="tab.result.kind==='explain'">
              <div class="res-explain">
                <div v-if="(tab.result as any).data" class="res-explain__header">
                  <span class="explain-driver">{{ (tab.result as any).data?.driver }}</span>
                  <span class="explain-format">{{ (tab.result as any).data?.format }}</span>
                </div>
                <ExplainTree :result="(tab.result as any).data" />
              </div>
            </template>
            <template v-else-if="tab.result.kind==='history'">
              <div class="res-list-toolbar"><span style="font-size:11px;color:var(--text-muted)">{{ (tab.result as any).items?.length }} entries</span></div>
              <div style="flex:1;overflow-y:auto">
                <div v-for="(item,i) in (tab.result as any).items" :key="i" class="res-list-item" @click="useSQLInTab(tab.id,item.sql)">
                  <div class="res-list-item__sql">{{ item.sql }}</div>
                  <div class="res-list-item__meta"><span :style="{color:item.error?'#f87171':'#4ade80'}">{{ item.error?'✗':'✓' }} {{ item.row_count }} rows</span><span>{{ item.duration_ms }}ms</span></div>
                </div>
                <div v-if="!(tab.result as any).items?.length" class="empty-state" style="font-size:12px">No history yet.</div>
              </div>
            </template>
            <template v-else-if="tab.result.kind==='saved'">
              <div class="res-list-toolbar"><span style="font-size:11px;color:var(--text-muted)">{{ (tab.result as any).queries?.length }} saved</span></div>
              <div style="flex:1;overflow-y:auto">
                <div v-for="q in (tab.result as any).queries" :key="q.id" class="res-list-item" @click="useSQLInTab(tab.id,q.sql)">
                  <div style="font-size:12px;font-weight:600;color:var(--text-primary)">{{ q.name }}</div>
                  <div class="res-list-item__sql">{{ q.sql }}</div>
                </div>
                <div v-if="!(tab.result as any).queries?.length" class="empty-state" style="font-size:12px">No saved queries.</div>
              </div>
            </template>
            <template v-else-if="tab.result.kind==='script'">
              <div style="flex:1;overflow-y:auto;padding:8px">
                <div v-for="sr in (tab.result as any).results" :key="sr.index" class="script-result">
                  <div class="script-result-header" :class="{'is-error':sr.error}">
                    <span class="script-result-num">#{{ sr.index+1 }}</span>
                    <code class="script-result-sql">{{ sr.sql.slice(0,80) }}{{ sr.sql.length>80?'…':'' }}</code>
                    <span class="script-result-meta">{{ sr.duration_ms }}ms</span>
                    <span v-if="sr.error" class="script-result-err">✗ {{ sr.error }}</span>
                    <span v-else-if="sr.columns.length" class="script-result-ok">{{ sr.row_count }} rows</span>
                    <span v-else class="script-result-ok">{{ sr.affected_rows }} affected</span>
                  </div>
                  <VirtualTable v-if="sr.columns.length&&!sr.error" :columns="sr.columns" :rows="sr.rows" style="max-height:200px" />
                </div>
              </div>
            </template>
          </div>
          <div v-else class="empty-state" style="font-size:12.5px">
            <svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" style="color:var(--text-muted)"><polyline points="16 18 22 12 16 6"/><polyline points="8 6 2 12 8 18"/></svg>
            Run a query to see results here.
          </div>
        </div>
        <div class="sql-resize-handle" @mousedown="(e) => onSqlResizeStart(e, tab.id)" :class="{'sql-resize-handle--active':resizingTabId===tab.id}">
          <div class="sql-resize-handle__bar" />
        </div>
        <div class="sql-panel" :style="{ height: tab.sqlHeight + 'px' }">
          <SQLPanel
            :ref="(el: any) => { if (el) sqlPanelRefs[tab.id] = el }"
            :conn-id="connId" :default-db="selected?.db" :table-name="selected?.table" :dark-mode="darkMode"
            :initial-sql="tab.initialSQL"
            @result="(p) => onSQLResult(tab.id, p)"
            @schema-changed="handleSQLSchemaChanged"
            @close="closeSqlTab(tab.id)"
          />
        </div>
      </div>
    </template>

    <!-- DIAGRAM TABS -->
    <template v-if="activeConn">
      <div v-for="tab in erViewTabs" :key="tab.id" v-show="activeSubTab === tab.id" style="display:flex;flex:1;min-height:0;flex-direction:column;overflow:hidden">
        <ERDiagramView :active-conn-id="connId" :initial-db="tab.db || selected?.db || null" />
      </div>
    </template>
  </div>

  <ColumnProfiler :show="profilerShow" :conn-id="connId" :table="activeTab?.table ?? ''" :column="activeTab?.columns[0] ?? ''" :database="activeTab?.db" @close="profilerShow=false" />

  <!-- Import modal -->
  <Teleport to="body">
    <div v-if="importOpen" class="imp-overlay" @click.self="importOpen=false">
      <div class="imp-modal">
        <div class="imp-header">
          <span class="imp-title">Import into <strong>{{ selected?.table }}</strong></span>
          <button class="imp-close" @click="importOpen=false">×</button>
        </div>
        <div class="imp-body">
          <div v-if="!importColumns.length" class="imp-drop" :class="{'imp-drop--over':importDragOver}" @dragover.prevent="importDragOver=true" @dragleave="importDragOver=false" @drop.prevent="onImportDrop">
            <svg width="28" height="28" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" style="color:var(--brand)"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="17 8 12 3 7 8"/><line x1="12" y1="3" x2="12" y2="15"/></svg>
            <div style="font-size:14px;font-weight:600;color:var(--text-primary)">Drop CSV or JSON here</div>
            <label class="base-btn base-btn--ghost base-btn--sm" style="cursor:pointer">Browse file<input type="file" accept=".csv,.json" style="display:none" @change="onImportFilePick" /></label>
          </div>
          <div v-else class="imp-preview">
            <div style="font-size:12px;color:var(--text-muted);margin-bottom:8px">{{ importRows.length }} rows · {{ importColumns.length }} columns <button class="base-btn base-btn--ghost base-btn--xs" style="margin-left:8px" @click="importColumns=[];importRows=[]">Change file</button></div>
            <div class="imp-table-wrap">
              <table class="imp-table">
                <thead><tr><th v-for="col in importColumns" :key="col">{{ col }}</th></tr></thead>
                <tbody>
                  <tr v-for="(row,i) in importRows.slice(0,5)" :key="i"><td v-for="(val,j) in row" :key="j">{{ val??'NULL' }}</td></tr>
                  <tr v-if="importRows.length>5"><td :colspan="importColumns.length" style="text-align:center;color:var(--text-muted);font-size:11px">… {{ importRows.length-5 }} more rows</td></tr>
                </tbody>
              </table>
            </div>
          </div>
          <div v-if="importError" class="notice notice--error" style="margin-top:10px">{{ importError }}</div>
        </div>
        <div class="imp-footer">
          <button class="base-btn base-btn--ghost base-btn--sm" @click="importOpen=false">Cancel</button>
          <button class="base-btn base-btn--primary base-btn--sm" :disabled="!importColumns.length||importLoading" @click="confirmImport">{{ importLoading?'Importing…':`Import ${importRows.length} rows` }}</button>
        </div>
      </div>
    </div>
  </Teleport>
</template>

<style scoped>
.sp-sidebar-toggle {
  flex-shrink: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  width: 28px;
  height: 28px;
  border: none;
  border-radius: 6px;
  background: transparent;
  color: var(--text-muted);
  cursor: pointer;
  transition: background .15s, color .15s;
  margin-left: 6px;
}

.sp-sidebar-toggle:hover {
  background: color-mix(in srgb, var(--bg-elevated) 70%, transparent);
  color: var(--text-primary);
}

.sp-toolbar {
  display: flex;
  align-items: center;
  padding: 8px 20px;
  border-bottom: 1px solid var(--border);
  background: linear-gradient(to bottom, var(--bg-surface), color-mix(in srgb, var(--bg-surface) 98%, transparent));
  flex-shrink: 0;
  min-height: 48px;
  overflow: visible;
  position: relative;
  z-index: 5;
  box-shadow: 0 1px 3px rgba(0,0,0,.03);
}

.sp-tabs { 
  display: flex;
  align-items: stretch;
  flex: 1;
  overflow-x: auto;
  scrollbar-width: none;
  gap: 6px;
}

.sp-tabs::-webkit-scrollbar { display: none; }

.sp-tab { 
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 0 16px;
  height: 36px;
  border: none;
  background: transparent;
  color: var(--text-muted);
  font-size: 13px;
  font-weight: 600;
  cursor: pointer;
  white-space: nowrap;
  transition: all .2s ease;
  border-radius: 8px;
  flex-shrink: 0;
  position: relative;
  letter-spacing: 0.01em;
}

.sp-tab:hover { 
  color: var(--text-primary);
  background: color-mix(in srgb, var(--bg-elevated) 70%, transparent);
}

.sp-tab--active { 
  color: var(--text-primary);
  background: var(--bg-body);
  box-shadow: 0 2px 8px rgba(0,0,0,.08), inset 0 0 0 1px var(--border);
}

.sp-tab svg { 
  opacity: 0.65;
  transition: all .2s ease;
}

.sp-tab:hover svg {
  opacity: 0.85;
}

.sp-tab--active svg { 
  opacity: 1;
  color: var(--brand);
}

.sp-tab__close { 
  display: flex;
  align-items: center;
  justify-content: center;
  width: 18px;
  height: 18px;
  border-radius: 5px;
  font-size: 15px;
  color: var(--text-muted);
  line-height: 1;
  transition: all .15s ease;
}

.sp-tab__close:hover { 
  background: var(--bg-elevated);
  color: var(--text-primary);
  transform: scale(1.1);
}

.sp-tab-new { 
  display: flex;
  align-items: center;
  gap: 7px;
  padding: 0 14px;
  height: 36px;
  border: none;
  background: transparent;
  color: var(--brand);
  font-size: 12.5px;
  font-weight: 700;
  cursor: pointer;
  white-space: nowrap;
  transition: all .2s ease;
  flex-shrink: 0;
  border-radius: 8px;
  letter-spacing: 0.02em;
}

.sp-tab-new:hover { 
  background: var(--brand-dim);
}

/* The + button sits outside .sp-tabs (which scrolls) so its menu is never clipped. */
.sp-new-wrap { position: relative; flex-shrink: 0; margin-left: 6px; }

.sp-new-menu {
  position: absolute;
  top: calc(100% + 6px);
  right: 0;
  z-index: 60;
  min-width: 220px;
  padding: 6px;
  background: var(--bg-elevated);
  border: 1px solid var(--border);
  border-radius: 10px;
  box-shadow: 0 16px 48px rgba(0,0,0,.35), 0 4px 16px rgba(0,0,0,.25);
}

.sp-new-menu__item {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
  padding: 8px 10px;
  border: none;
  border-radius: 7px;
  background: none;
  color: var(--text-primary);
  cursor: pointer;
  text-align: left;
  transition: background .12s ease;
}
.sp-new-menu__item:hover { background: var(--bg-surface); }
.sp-new-menu__item svg { color: var(--brand); flex-shrink: 0; }
.sp-new-menu__label { display: block; font-size: 13px; font-weight: 600; }
.sp-new-menu__hint  { display: block; font-size: 11px; color: var(--text-muted); margin-top: 1px; }

.sp-no-conn { 
  flex: 1;
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 14px;
}
.panel-header { display:flex;align-items:center;justify-content:space-between;padding:10px 14px;border-bottom:1px solid var(--border);font-size:12px;font-weight:600;color:var(--text-secondary);flex-shrink:0;background:color-mix(in srgb,var(--bg-surface) 95%,transparent); }
.driver-badge { display:inline-flex;align-items:center;justify-content:center;width:24px;height:18px;border-radius:4px;font-size:9px;font-weight:700;color:#fff;letter-spacing:.4px; }
.schema-type-badge { display:inline-flex;align-items:center;padding:2px 8px;border-radius:5px;font-size: 12px;font-weight:700;background:var(--bg-elevated);color:var(--text-muted);border:1px solid var(--border); }
.empty-state { display:flex;flex-direction:column;align-items:center;justify-content:center;gap:12px;min-height:240px;text-align:center;color:var(--text-muted);padding:32px;font-size:13px; }
.empty-state svg { opacity:.4; }

/* ── Browse Toolbar (Modern & Spacious) ───────────────────────── */
/* Wraps instead of squeezing: when the pane is narrow the search field and
   then the action buttons drop onto their own rows. */
.browse-toolbar { padding:6px 12px;border-bottom:1px solid var(--border);background:var(--bg-surface);display:flex;align-items:center;flex-wrap:wrap;gap:6px 10px;flex-shrink:0;min-height:38px; }
.browse-toolbar__info { display:flex;align-items:center;gap:6px;flex-shrink:0;min-width:0; }
.browse-toolbar__title { font-size:13px;font-weight:600;color:var(--text-primary);white-space:nowrap;overflow:hidden;text-overflow:ellipsis;max-width:180px; }
.browse-toolbar__meta { font-size:10px;color:var(--text-muted);background:var(--bg-elevated);padding:1px 6px;border-radius:4px;font-weight:600;flex-shrink:0; }
.browse-toolbar__filter { display:flex;align-items:center;gap:4px;flex:1 1 240px;min-width:200px; }
.browse-toolbar__actions { display:flex;align-items:center;flex-wrap:wrap;gap:4px;flex-shrink:0;max-width:100%; }
.export-all-toggle { flex-shrink:0;display:flex;align-items:center;gap:4px;height:24px;padding:0 8px;border:1px solid var(--border);border-radius:5px;background:var(--bg-body);color:var(--text-muted);font-size:10px;font-weight:700;letter-spacing:0.3px;cursor:pointer;white-space:nowrap; }
.export-all-toggle input { margin:0;cursor:pointer; }
.browse-toolbar__empty { font-size:13px;color:var(--text-muted); }
.filter-mode-btn { flex-shrink:0;height:24px;padding:0 8px;border:1px solid var(--border);border-radius:5px;background:var(--bg-body);color:var(--text-muted);font-size:10px;font-weight:700;font-family:var(--mono,monospace);letter-spacing:0.3px;cursor:pointer;transition:border-color .15s,color .15s;white-space:nowrap; }
.filter-mode-btn:hover,.filter-mode-btn--sql { border-color:var(--brand);color:var(--brand); }
.filter-inline-input { flex:1;min-width:0;height:24px;padding:0 8px;border:1px solid var(--border);border-radius:5px;background:var(--bg-body);color:var(--text-primary);font-size:12px;font-family:var(--mono,monospace);outline:none;transition:border-color .15s; }
.filter-inline-input:focus { border-color:var(--brand); }
.filter-inline-input--active { border-color:var(--brand);background:var(--bg-surface); }
.filter-clear-btn { flex-shrink:0;width:20px;height:20px;border:none;background:none;color:var(--text-muted);font-size:11px;cursor:pointer;border-radius:4px;display:flex;align-items:center;justify-content:center;padding:0; }
.filter-clear-btn:hover { background:var(--bg-elevated);color:var(--text-primary); }
.filter-inline-error { flex-shrink:0;width:18px;height:18px;border-radius:50%;background:var(--danger);color:#fff;font-size:11px;font-weight:700;display:flex;align-items:center;justify-content:center;cursor:default; }

/* ── Browse SQL panel (editor above the data grid) ─────────────── */
.browse-sql { flex-shrink:0;border-bottom:1px solid var(--border);background:var(--bg-surface);display:flex;flex-direction:column; }
.browse-sql__bar { display:flex;align-items:center;gap:8px;padding:4px 12px;min-height:30px; }
.browse-sql__toggle { display:flex;align-items:center;gap:5px;border:none;background:none;padding:2px 4px;color:var(--text-muted);font-size:10px;font-weight:700;letter-spacing:0.4px;cursor:pointer;border-radius:4px; }
.browse-sql__toggle:hover { color:var(--text-primary);background:var(--bg-elevated); }
.browse-sql__badge { font-size:10px;font-weight:700;color:var(--brand);background:var(--brand-dim);padding:1px 7px;border-radius:4px;letter-spacing:0.3px;flex-shrink:0; }
.browse-sql__error-inline { font-size:11px;color:var(--danger);overflow:hidden;text-overflow:ellipsis;white-space:nowrap;min-width:0; }
.browse-sql__hint { font-size:10px;color:var(--text-muted);font-family:var(--mono,monospace);flex-shrink:0; }
.browse-sql__editor { height:96px;border-top:1px solid var(--border);display:flex;flex-direction:column;overflow:hidden; }


/* ── Sidebar Panel (Consistent Width & Styling) ───────────────── */
.sidebar-panel { 
  width: 260px;
  flex-shrink: 0;
  border-right: 1px solid var(--border);
  display: flex;
  flex-direction: column;
  background: var(--bg-surface);
  overflow: hidden;
  box-shadow: 2px 0 12px rgba(0,0,0,.03);
}
.sql-resize-handle { flex-shrink:0;height:6px;cursor:ns-resize;background:var(--bg-surface);border-top:1px solid var(--border);display:flex;align-items:center;justify-content:center;user-select:none;transition:background .15s; }
.sql-resize-handle:hover,.sql-resize-handle--active { background:var(--brand-dim); }
.sql-resize-handle__bar { width:32px;height:3px;border-radius:2px;background:var(--border); }
.sql-resize-handle:hover .sql-resize-handle__bar,.sql-resize-handle--active .sql-resize-handle__bar { background:var(--brand); }
.sql-panel { flex-shrink:0;display:flex;flex-direction:column;background:var(--bg-surface);overflow:hidden; }
.res-tabs { display:flex;align-items:center;gap:0;background:var(--bg-elevated);border-bottom:1px solid var(--border);flex-shrink:0;min-height:32px;padding:0 4px;overflow-x:auto;scrollbar-width:none; }
.res-tabs::-webkit-scrollbar { display:none; }
.res-tab { display:flex;align-items:center;gap:5px;padding:0 10px;height:32px;border:none;border-radius:0;background:transparent;color:var(--text-muted);font-size:11.5px;cursor:pointer;white-space:nowrap;transition:color .1s,background .1s;border-bottom:2px solid transparent; }
.res-tab:hover:not(:disabled) { color:var(--text-primary);background:var(--bg-surface); }
.res-tab--active { color:var(--text-primary);border-bottom-color:var(--brand); }
.res-tab:disabled { opacity:.35;cursor:default; }
.res-tab__badge { background:var(--brand-dim);color:var(--brand);border-radius:10px;padding:0 5px;font-size:10px;font-weight:700; }
.res-meta { font-size:11px;color:var(--text-muted);padding:0 4px; }
.res-error { display:flex;align-items:flex-start;gap:8px;padding:12px;font-size:12px;color:var(--danger);background:var(--danger-bg);border-bottom:1px solid var(--danger-bg);line-height:1.5;flex-shrink:0; }
.res-ok { display:flex;align-items:center;gap:6px;padding:20px 16px;font-size:13px;color:var(--text-primary);font-weight:500; }
.res-explain { flex:1;min-height:0;display:flex;flex-direction:column;overflow:hidden; }
.res-explain__header { display:flex;gap:8px;padding:6px 12px;border-bottom:1px solid var(--border);background:var(--bg-surface);flex-shrink:0; }
.explain-driver,.explain-format { font-size:11px;padding:2px 6px;border-radius:4px;background:var(--bg-elevated);color:var(--text-muted);font-weight:600; }
.res-list-toolbar { display:flex;align-items:center;justify-content:space-between;padding:6px 12px;border-bottom:1px solid var(--border);background:var(--bg-surface);flex-shrink:0; }
.res-list-item { padding:8px 12px;border-bottom:1px solid var(--border);cursor:pointer;transition:background .1s; }
.res-list-item:hover { background:var(--bg-elevated); }
.res-list-item__sql { font-size:12px;color:var(--text-primary);font-family:var(--mono,monospace);overflow:hidden;text-overflow:ellipsis;white-space:nowrap;max-width:100%; }
.res-list-item__meta { display:flex;gap:10px;margin-top:3px;font-size:11px;color:var(--text-muted); }
.script-result { margin-bottom:8px;border:1px solid var(--border);border-radius:6px;overflow:hidden; }
.script-result-header { display:flex;align-items:center;gap:8px;padding:6px 10px;background:var(--bg-surface);font-size:11.5px; }
.script-result-header.is-error { background:var(--danger-bg); }
.script-result-num { font-weight:700;color:var(--text-muted); }
.script-result-sql { flex:1;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;font-size:11px;color:var(--text-primary); }
.script-result-meta { color:var(--text-muted); }
.script-result-ok { color:var(--success); }
.script-result-err { color:var(--danger); }
.imp-overlay { position:fixed;inset:0;background:rgba(0,0,0,.55);display:flex;align-items:center;justify-content:center;z-index:1000; }
.imp-modal { background:var(--bg-elevated);border:1px solid var(--border);border-radius:10px;width:min(720px,94vw);max-height:80vh;display:flex;flex-direction:column;box-shadow:0 24px 64px rgba(0,0,0,.5); }
.imp-header { display:flex;align-items:center;justify-content:space-between;padding:14px 20px;border-bottom:1px solid var(--border); }
.imp-title { font-size:14px;color:var(--text-secondary); }
.imp-close { background:transparent;border:none;font-size:20px;color:var(--text-muted);cursor:pointer;padding:0 4px;line-height:1; }
.imp-body { flex:1;min-height:0;overflow-y:auto;padding:20px; }
.imp-footer { padding:12px 20px;border-top:1px solid var(--border);display:flex;gap:8px;justify-content:flex-end; }
.imp-drop { border:2px dashed var(--border);border-radius:10px;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:10px;padding:40px 20px;text-align:center;transition:border-color .15s,background .15s;cursor:default; }
.imp-drop--over { border-color:var(--brand);background:var(--brand-dim); }
.imp-table-wrap { max-height:280px;overflow:auto;border:1px solid var(--border);border-radius:6px; }
.imp-table { width:100%;border-collapse:collapse;font-size:12px; }
.imp-table th { padding:6px 12px;background:var(--bg-surface);border-bottom:1px solid var(--border);font-weight:600;text-align:left;color:var(--text-muted);white-space:nowrap; }
.imp-table td { padding:5px 12px;border-bottom:1px solid var(--border);color:var(--text-primary);font-family:var(--mono,monospace);white-space:nowrap; }

/* ── Explorer View (Modern & Minimalist) ──────────────────────── */
.explorer-view { 
  display: grid;
  grid-template-columns: 340px minmax(0, 1fr);
  flex: 1;
  min-height: 0;
  height: 0; /* force grid children to respect parent height so scroll works */
  overflow: hidden;
  background: var(--bg-body);
}

.explorer-sidebar { 
  border-right: 1px solid var(--border);
  background: var(--bg-surface);
  display: flex;
  flex-direction: column;
  min-height: 0;
  overflow: hidden;
  box-shadow: 2px 0 16px rgba(0,0,0,.04);
  height: 100%;
}

.explorer-sidebar__head { 
  padding: 20px;
  border-bottom: 1px solid var(--border);
  flex-shrink: 0;
  background: linear-gradient(to bottom, var(--bg-surface), color-mix(in srgb, var(--bg-surface) 98%, transparent));
}

.explorer-db-select {
  width: 100%;
  font-size: 14px;
  font-weight: 600;
  padding: 12px 16px;
  border: 1px solid var(--border);
  border-radius: 10px;
  background: var(--bg-elevated);
  color: var(--text-primary);
  cursor: pointer;
  transition: all .15s ease;
}

.explorer-db-select:hover {
  border-color: color-mix(in srgb, var(--border) 65%, var(--brand) 35%);
  background: var(--bg-body);
}

.explorer-db-select:focus {
  outline: none;
  border-color: var(--brand);
  box-shadow: 0 0 0 4px color-mix(in srgb, var(--brand) 18%, transparent);
}

.explorer-detail { 
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  overflow-x: hidden;
  padding: 24px;
  display: flex;
  flex-direction: column;
  gap: 20px;
  background: var(--bg-body);
}

.explorer-detail::-webkit-scrollbar {
  width: 8px;
}

.explorer-detail::-webkit-scrollbar-track {
  background: transparent;
}

.explorer-detail::-webkit-scrollbar-thumb {
  background: var(--border);
  border-radius: 6px;
  border: 2px solid var(--bg-body);
}

.explorer-detail::-webkit-scrollbar-thumb:hover {
  background: color-mix(in srgb, var(--border) 60%, var(--brand) 40%);
}

.explorer-empty { 
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 14px;
  min-height: 300px;
  text-align: center;
  color: var(--text-muted);
  padding: 40px;
  font-size: 14px;
}

.explorer-empty p {
  font-weight: 500;
  opacity: 0.8;
}

.explorer-hero { 
  padding: 28px 32px;
  border: 1px solid var(--border);
  border-radius: var(--r-lg);
  background: var(--bg-surface);
  box-shadow: 0 4px 16px rgba(0,0,0,.06);
  position: relative;
  overflow: hidden;
  flex-shrink: 0;
}

.explorer-hero::before {
  content: '';
  position: absolute;
  top: 0;
  right: 0;
  width: 200px;
  height: 200px;
  display: none;
  pointer-events: none;
}

.explorer-hero__kicker { 
  font-size: 12px;
  font-weight: 600;
  color: var(--brand);
  opacity: 0.9;
  position: relative;
  z-index: 1;
}

.explorer-hero__title { 
  font-size: 26px;
  font-weight: 600;
  color: var(--text-primary);
  margin-top: 8px;
  position: relative;
  z-index: 1;
  letter-spacing: -0.02em;
}

.explorer-hero__sub { 
  color: var(--text-muted);
  margin-top: 6px;
  font-size: 14px;
  font-weight: 500;
  position: relative;
  z-index: 1;
}

.explorer-panels { 
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(300px, 1fr));
  gap: 20px;
  flex-shrink: 0;
}

.explorer-panel { 
  border: 1px solid var(--border);
  border-radius: 12px;
  background: var(--bg-elevated);
  overflow: hidden;
  box-shadow: 0 1px 3px rgba(0,0,0,.03);
  transition: box-shadow .2s ease, border-color .2s ease;
  display: flex;
  flex-direction: column;
  flex-shrink: 0; /* prevent flex-parent from squishing panel content */
}

.explorer-panel:hover {
  border-color: color-mix(in srgb, var(--border) 70%, var(--brand) 30%);
}

.explorer-panel__count {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  min-width: 22px;
  height: 18px;
  padding: 0 6px;
  font-size: 10px;
  font-weight: 700;
  color: var(--brand);
  background: color-mix(in srgb, var(--brand) 12%, transparent);
  border-radius: 9px;
  letter-spacing: 0;
  text-transform: none;
}

/* ── Native explorer tables (no DataTable component) ──────────── */
.ex-table-scroll {
  overflow-x: auto;
  overflow-y: auto;
  max-height: 420px;
}

.ex-table-scroll::-webkit-scrollbar {
  width: 8px;
  height: 8px;
}

.ex-table-scroll::-webkit-scrollbar-track {
  background: transparent;
}

.ex-table-scroll::-webkit-scrollbar-thumb {
  background: var(--border);
  border-radius: 6px;
  border: 2px solid var(--bg-elevated);
}

.ex-table-scroll::-webkit-scrollbar-thumb:hover {
  background: color-mix(in srgb, var(--border) 60%, var(--brand) 40%);
}

.ex-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
  background: var(--bg-elevated);
}

.ex-table thead th {
  position: sticky;
  top: 0;
  z-index: 1;
  text-align: left;
  padding: 10px 16px;
  font-size: 12px;
  font-weight: 700;
  color: var(--text-muted);
  background: color-mix(in srgb, var(--bg-surface) 60%, var(--bg-elevated));
  border-bottom: 1px solid var(--border);
  white-space: nowrap;
}

.ex-table tbody td {
  padding: 11px 16px;
  border-bottom: 1px solid color-mix(in srgb, var(--border) 50%, transparent);
  color: var(--text-primary);
  vertical-align: top;
  line-height: 1.5;
}

.ex-table tbody tr:last-child td {
  border-bottom: none;
}

.ex-table tbody tr {
  transition: background .12s ease;
}

.ex-table tbody tr:hover {
  background: color-mix(in srgb, var(--brand) 4%, transparent);
}

.ex-table__key {
  font-weight: 600;
  color: var(--text-primary);
  white-space: nowrap;
}

.ex-table__dim {
  color: var(--text-muted);
  opacity: 0.5;
}

.ex-code-inline {
  display: inline-block;
  padding: 2px 8px;
  font-family: var(--mono, 'SF Mono', 'Monaco', 'Cascadia Code', monospace);
  font-size: 12px;
  background: color-mix(in srgb, var(--bg-app) 60%, var(--bg-surface));
  color: var(--text-primary);
  border-radius: 5px;
  border: 1px solid color-mix(in srgb, var(--border) 50%, transparent);
}

.ex-code-inline--def {
  white-space: pre-wrap;
  word-break: break-word;
  max-width: 360px;
}

.ex-pill {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: 2px 9px;
  font-size: 12px;
  font-weight: 700;
  border-radius: 6px;
}

.ex-pill--solid {
  background: color-mix(in srgb, var(--text-muted) 18%, transparent);
  color: var(--text-primary);
}

.ex-pill--muted {
  background: color-mix(in srgb, var(--text-muted) 10%, transparent);
  color: var(--text-muted);
}

.ex-pill--brand {
  background: color-mix(in srgb, var(--brand) 18%, transparent);
  color: var(--brand);
}

.explorer-panel__header { 
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 12px 18px;
  border-bottom: 1px solid var(--border);
  font-size: 12px;
  font-weight: 600;
  color: var(--text-muted);
  background: linear-gradient(to bottom, 
    color-mix(in srgb, var(--bg-surface) 70%, transparent),
    transparent
  );
}

.explorer-panel__header--with-action {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 8px 12px 8px 18px;
}

.explorer-copy-btn {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 6px 12px;
  background: var(--bg-elevated);
  border: 1px solid var(--border);
  border-radius: 6px;
  color: var(--text-muted);
  font-size: 12px;
  font-weight: 600;
  cursor: pointer;
  transition: all .15s ease;
}

.explorer-copy-btn:hover {
  background: var(--bg-surface);
  color: var(--brand);
  border-color: color-mix(in srgb, var(--border) 60%, var(--brand) 40%);
}

.explorer-panel--code {
  display: flex;
  flex-direction: column;
}

.explorer-code { 
  margin: 0;
  padding: 18px 20px;
  white-space: pre;
  overflow: auto;
  max-height: 480px;
  color: var(--text-primary);
  background: color-mix(in srgb, var(--bg-app) 97%, var(--bg-surface) 3%);
  font-size: 12.5px;
  line-height: 1.6;
  font-family: var(--mono, 'SF Mono', 'Monaco', 'Cascadia Code', monospace);
  border-radius: 0;
  tab-size: 2;
}

.explorer-code::-webkit-scrollbar {
  width: 10px;
  height: 10px;
}

.explorer-code::-webkit-scrollbar-track {
  background: color-mix(in srgb, var(--bg-app) 90%, transparent);
}

.explorer-code::-webkit-scrollbar-thumb {
  background: var(--border);
  border-radius: 6px;
  border: 2px solid transparent;
  background-clip: content-box;
}

.explorer-code::-webkit-scrollbar-thumb:hover {
  background: color-mix(in srgb, var(--border) 60%, var(--brand) 40%);
  background-clip: content-box;
}

.explorer-code::-webkit-scrollbar-corner {
  background: transparent;
}

@keyframes spin { to { transform:rotate(360deg); } }
@media (max-width: 960px) {
  .explorer-view { grid-template-columns:1fr; }
  .explorer-panels { grid-template-columns:1fr; }
}

/* ── Table tabs bar ─────────────────────────────────────────────── */
.table-tab-bar {
  display: flex;
  align-items: center;
  gap: 2px;
  padding: 4px 8px;
  border-bottom: 1px solid var(--border);
  background: var(--bg-surface);
  overflow-x: auto;
  scrollbar-width: none;
  flex-shrink: 0;
}
.table-tab-bar::-webkit-scrollbar { display: none; }

.table-tab-btn {
  display: flex;
  align-items: center;
  gap: 5px;
  padding: 3px 8px 3px 7px;
  border: none;
  border-radius: 5px;
  background: transparent;
  color: var(--text-muted);
  font-size: 12px;
  font-weight: 500;
  cursor: pointer;
  white-space: nowrap;
  flex-shrink: 0;
  transition: background .12s, color .12s;
}
.table-tab-btn:hover { background: var(--bg-elevated); color: var(--text-primary); }
.table-tab-btn--active {
  background: var(--bg-body);
  color: var(--text-primary);
  box-shadow: 0 1px 4px rgba(0,0,0,.08), inset 0 0 0 1px var(--border);
}
.table-tab-btn--active svg { color: var(--brand); opacity: 1; }
.table-tab-btn svg { opacity: 0.6; }

.table-tab-btn__name { max-width: 120px; overflow: hidden; text-overflow: ellipsis; }

.table-tab-btn__dirty {
  font-size: 9px;
  color: var(--brand);
  line-height: 1;
  flex-shrink: 0;
}

.table-tab-btn__close {
  display: flex;
  align-items: center;
  justify-content: center;
  width: 16px;
  height: 16px;
  border-radius: 4px;
  font-size: 14px;
  color: var(--text-muted);
  line-height: 1;
  flex-shrink: 0;
  transition: background .12s, color .12s;
}
.table-tab-btn__close:hover { background: var(--bg-elevated); color: var(--text-primary); }
</style>
