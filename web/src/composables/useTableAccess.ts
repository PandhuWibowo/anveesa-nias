// Table Access — least-privilege table grants.
//
// Users see which tables their own database login can read or change (R C U D)
// and request what they lack; reviewers grant it from a tables × principals
// matrix. The database catalog is the source of truth; see
// server/handlers/table_access*.go and docs/09-table-access.md.

import axios from 'axios'

export type Priv = 'SELECT' | 'INSERT' | 'UPDATE' | 'DELETE'

/** Display order and the letters used everywhere in the UI. */
export const PRIVS: { key: Priv; letter: string; label: string; verb: string }[] = [
  { key: 'SELECT', letter: 'R', label: 'Read', verb: 'read rows' },
  { key: 'INSERT', letter: 'C', label: 'Create', verb: 'insert rows' },
  { key: 'UPDATE', letter: 'U', label: 'Update', verb: 'update rows' },
  { key: 'DELETE', letter: 'D', label: 'Delete', verb: 'delete rows' },
]

export const PRIV_LETTER: Record<Priv, string> = { SELECT: 'R', INSERT: 'C', UPDATE: 'U', DELETE: 'D' }

export interface PrivSource {
  kind: 'direct' | 'role' | 'public' | 'owner' | 'superuser' | 'database' | 'global'
  via?: string
}

export interface PrivState {
  has: boolean
  sources?: PrivSource[]
}

export interface Identity {
  auth_mode: 'shared' | 'per_user'
  has_personal_login: boolean
  principal: string
  db_user: string
  host?: string
  direct_roles: string[]
  roles: string[]
  is_superuser: boolean
  /** personal (linked in Settings › Users) | private_owner (own private connection) | connection (the connection's saved user) | none */
  login_source: 'personal' | 'private_owner' | 'connection' | 'none'
  can_request: boolean
  reason?: 'shared_login' | 'no_login' | 'login_not_found'
}

export interface MyTable {
  schema: string
  name: string
  kind: string
  rows: number
  comment?: string
  privileges: Record<Priv, PrivState>
  schema_usage: boolean
  pending: Priv[]
}

export interface MyAccess {
  connection: { id: number; name: string; driver: string }
  database: string
  databases: string[]
  identity: Identity
  tables: MyTable[]
  summary: { total: number; accessible: number; pending_requests: number }
}

export interface RequestItem {
  id: number
  schema: string
  table: string
  privileges: Priv[]
  granted_privileges: Priv[]
}

export type RequestStatus = 'pending' | 'in_approval' | 'granted' | 'rejected' | 'cancelled' | 'failed'

export interface AccessRequest {
  id: number
  conn_id: number
  database: string
  requester_id: number
  requester_name: string
  grantee: string
  reason: string
  status: RequestStatus
  granted_to: string
  decided_by: string
  decision_note: string
  approval_request_ids: number[]
  error?: string
  created_at: string
  updated_at: string
  decided_at?: string
  items: RequestItem[]
}

export interface Principal {
  key: string
  name: string
  host?: string
  is_role: boolean
  can_login: boolean
  is_superuser: boolean
  member_of: string[]
  inherits: string[]
  nias_users?: string[]
  is_connection_login: boolean
}

export interface MatrixTable {
  schema: string
  name: string
  kind: string
  rows: number
  comment?: string
  owner?: string
  grants: Record<string, Priv[]>
  is_new?: boolean
}

export interface PendingCell {
  request_id: number
  principal: string
  schema: string
  table: string
  privileges: Priv[]
}

export interface Matrix {
  connection: { id: number; name: string; driver: string; login: string }
  driver: 'postgres' | 'mysql'
  database: string
  databases: string[]
  principals: Principal[]
  tables: MatrixTable[]
  database_grants: Record<string, Priv[]>
  global_grants: Record<string, Priv[]>
  pending: PendingCell[]
  can_manage: boolean
}

export interface Change {
  principal: string
  schema: string
  table: string
  grant: Priv[]
  revoke: Priv[]
}

export interface GrantBatch {
  database?: string
  statements: string[]
}

export interface PlanItem {
  action: 'grant' | 'revoke'
  principal: string
  schema: string
  table: string
  privileges: Priv[]
}

export interface PlanResult {
  batches: GrantBatch[]
  items: PlanItem[]
  warnings: string[]
  approval_required?: boolean
  workflows?: { id: number; name: string }[]
  status?: string
  requests?: { id: number; title: string }[]
}

export interface NewTable {
  id: number
  database: string
  schema: string
  table: string
  state: string
  first_seen_at: string
}

export interface Inbox {
  requests: AccessRequest[]
  recent: AccessRequest[]
  new_tables: NewTable[]
  tracking: boolean
}

const base = (connId: number) => `/api/connections/${connId}/table-access`

export const tableAccessApi = {
  me: (connId: number, database?: string) =>
    axios.get<MyAccess>(`${base(connId)}/me`, { params: database ? { database } : {} }).then((r) => r.data),
  myRequests: (connId: number) => axios.get<AccessRequest[]>(`${base(connId)}/me/requests`).then((r) => r.data ?? []),
  createRequest: (connId: number, body: { database: string; reason: string; items: { schema: string; table: string; privileges: Priv[] }[] }) =>
    axios.post<AccessRequest>(`${base(connId)}/requests`, body).then((r) => r.data),
  cancelRequest: (connId: number, id: number) => axios.delete(`${base(connId)}/requests/${id}`),
  matrix: (connId: number, database?: string) =>
    axios.get<Matrix>(`${base(connId)}/matrix`, { params: database ? { database } : {} }).then((r) => r.data),
  plan: (connId: number, body: { database: string; changes: Change[]; mode: 'preview' | 'apply' | 'request'; workflow_id?: number; title?: string; description?: string }) =>
    axios.post<PlanResult>(`${base(connId)}/plan`, body).then((r) => r.data),
  inbox: (connId: number) => axios.get<Inbox>(`${base(connId)}/inbox`).then((r) => r.data),
  scan: (connId: number, database: string) =>
    axios.post<{ baseline: boolean; found: NewTable[]; new_tables: NewTable[] }>(`${base(connId)}/scan`, { database }).then((r) => r.data),
  dismiss: (connId: number, ids: number[]) => axios.post(`${base(connId)}/new-tables/dismiss`, { ids }),
  decide: (
    connId: number,
    id: number,
    body: { action: 'approve' | 'reject'; note?: string; items?: { id: number; privileges: Priv[] }[]; grantee?: string; mode?: 'apply' | 'request'; workflow_id?: number },
  ) => axios.post<{ status: string; plan?: PlanResult }>(`${base(connId)}/requests/${id}/decide`, body).then((r) => r.data),
}

/**
 * Effective privileges of a principal on a table, computed from the matrix the
 * same way the server does for "My access" (direct grants, inherited roles,
 * PUBLIC, owner, superuser, MySQL database-wide and global grants).
 */
export function effectiveFor(m: Matrix, p: Principal, t: MatrixTable): Record<Priv, PrivState> {
  const out = {} as Record<Priv, PrivState>
  for (const { key } of PRIVS) out[key] = { has: false, sources: [] }
  const add = (priv: string, s: PrivSource) => {
    const st = out[priv as Priv]
    if (!st) return
    st.has = true
    st.sources!.push(s)
  }
  if (p.is_superuser && m.driver === 'postgres') {
    for (const { key } of PRIVS) add(key, { kind: 'superuser' })
    return out
  }
  for (const k of [p.key, ...p.inherits]) {
    const via = k === p.key ? undefined : k
    if (t.owner && t.owner === k) for (const { key } of PRIVS) add(key, { kind: 'owner', via })
    for (const priv of t.grants[k] ?? []) add(priv, via ? { kind: 'role', via } : { kind: 'direct' })
    if (m.driver !== 'postgres') {
      for (const priv of m.database_grants[k] ?? []) add(priv, { kind: 'database', via })
      for (const priv of m.global_grants[k] ?? []) add(priv, { kind: 'global', via })
    }
  }
  for (const priv of t.grants.PUBLIC ?? []) add(priv, { kind: 'public' })
  return out
}

export function describeSource(s: PrivSource): string {
  switch (s.kind) {
    case 'direct': return 'granted directly'
    case 'role': return `via role ${s.via}`
    case 'public': return 'granted to everyone (PUBLIC)'
    case 'owner': return s.via ? `owner (via ${s.via})` : 'table owner'
    case 'superuser': return 'superuser'
    case 'database': return s.via ? `database-wide grant via ${s.via}` : 'database-wide grant'
    case 'global': return s.via ? `server-wide grant via ${s.via}` : 'server-wide grant'
  }
  return s.kind
}

export function describeSources(st: PrivState | undefined): string {
  if (!st?.has || !st.sources?.length) return 'No access'
  return [...new Set(st.sources.map(describeSource))].join(' · ')
}

export const STATUS_LABEL: Record<RequestStatus, string> = {
  pending: 'Waiting for review',
  in_approval: 'In approval workflow',
  granted: 'Granted',
  rejected: 'Declined',
  cancelled: 'Cancelled',
  failed: 'Failed',
}

export const STATUS_BADGE: Record<RequestStatus, string> = {
  pending: 'badge--warning',
  in_approval: 'badge--info',
  granted: 'badge--success',
  rejected: 'badge--danger',
  cancelled: 'badge--default',
  failed: 'badge--danger',
}

/** "permission denied for table orders" / "SELECT command denied … for table 'orders'". */
export function parsePermissionError(message: string): { table: string; priv: Priv } | null {
  const pg = /permission denied for (?:table|relation|view) ("?)([\w$.]+)\1/i.exec(message)
  if (pg) return { table: pg[2], priv: 'SELECT' }
  const my = /(SELECT|INSERT|UPDATE|DELETE) command denied to user .* for table [`']?([\w$.]+?)[`']?(?:\s|$)/i.exec(message)
  if (my) return { table: my[2], priv: my[1].toUpperCase() as Priv }
  return null
}

export function timeAgo(ts: string): string {
  if (!ts) return ''
  const d = new Date(ts.includes('T') || ts.endsWith('Z') ? ts : ts.replace(' ', 'T') + 'Z')
  const s = Math.round((Date.now() - d.getTime()) / 1000)
  if (Number.isNaN(s)) return ts
  if (s < 60) return 'just now'
  if (s < 3600) return `${Math.floor(s / 60)}m ago`
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`
  return `${Math.floor(s / 86400)}d ago`
}
