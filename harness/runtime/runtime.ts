// The shared capture runtime (ADR 26-11-06-596 §3): the save-back export,
// reconsideration and acknowledged handoff every coding harness's capture
// command runs, the launcher's preparation under the capture lock, and the
// system-layer trust writer. It owns the transaction, locking discipline,
// safe file access, reference resolution and baseline projection; the vendor
// semantics of a harness's credential documents and native store are its
// adapter's (harness/<directory>/adapter.ts), selected by its declaration.
//
// main.ts is the command that runs it. discobox-harness-bundle compiles both,
// and every adapter, to ES modules when it stages a bundle.
import cp from 'node:child_process'
import crypto from 'node:crypto'
import fs from 'node:fs'
import path from 'node:path'
import { pathToFileURL } from 'node:url'
import { jsonc, parse, project } from './settings.mjs'
import type {
  Accepted,
  Adapter,
  CommandOptions,
  Credential,
  Credentials,
  Declaration,
  Definition,
  Export,
  File,
  HandoffState,
  Helpers,
  Input,
  Login,
  PlanContext,
  PlanItem,
  Planned,
  PrepareContext,
  Renewal,
  Sentinels,
  Stored,
  Vendor,
} from './types.ts'

const REFRESH = 'discobox-refresh-happens-in-the-control-plane'
const FAR_FUTURE = 4102444800000

// errno is a filesystem error's code, or undefined for anything else.
const errno = (e: unknown): string | undefined =>
  e && typeof e === 'object' && 'code' in e ? String((e as { code: unknown }).code) : undefined

const canonical = (x: unknown): unknown =>
  Array.isArray(x)
    ? x.map(canonical)
    : x && typeof x === 'object'
      ? Object.fromEntries(
          Object.keys(x)
            .sort()
            .map((k) => [k, canonical((x as Record<string, unknown>)[k])]),
        )
      : x
const hash = (x: unknown): string =>
  crypto
    .createHash('sha256')
    .update(JSON.stringify(canonical(x)))
    .digest('hex')
const reference = (name: string): { $secret: string } => ({ $secret: name })
const json = (x: unknown): string => JSON.stringify(x, null, 2) + '\n'
function safePath(p: string): string {
  const home = path.resolve(process.env.HOME ?? ''),
    absolute = path.resolve(home, p)
  if (!absolute.startsWith(home + path.sep)) throw Error('path')
  let cursor = home
  for (const part of p.split('/')) {
    cursor = path.join(cursor, part)
    try {
      if (fs.lstatSync(cursor).isSymbolicLink()) throw Error('symlink')
    } catch (e) {
      if (errno(e) !== 'ENOENT') throw e
    }
  }
  return absolute
}
function read(p: string): string {
  const f = safePath(p)
  const st = fs.statSync(f)
  if (!st.isFile() || st.size > 2 * 1024 * 1024) throw Error('file')
  return fs.readFileSync(f, 'utf8')
}
function atomic(p: string, content: string, durable = false): void {
  const f = safePath(p)
  fs.mkdirSync(path.dirname(f), { recursive: true, mode: 0o700 })
  const tmp = f + '.capture-' + crypto.randomBytes(8).toString('hex')
  try {
    fs.writeFileSync(tmp, content, { mode: 0o600, flag: 'wx' })
    if (durable) {
      const fd = fs.openSync(tmp, 'r')
      try {
        fs.fsyncSync(fd)
      } finally {
        fs.closeSync(fd)
      }
    }
    fs.renameSync(tmp, f)
    if (durable) {
      const fd = fs.openSync(path.dirname(f), 'r')
      try {
        fs.fsyncSync(fd)
      } finally {
        fs.closeSync(fd)
      }
    }
  } finally {
    try {
      fs.unlinkSync(tmp)
    } catch {}
  }
}
// command runs a vendor CLI with argv, never through a shell. The agent's
// export and handoff are bounded; prepare's context runs it with no timeout,
// as the launcher always ran an import: opencode's standalone server can take
// most of a minute to start in a busy box, and an import killed halfway would
// be retried at every launch.
function command(
  bin: string,
  args: string[],
  input: string,
  { timeout = 45000 }: CommandOptions = {},
): string {
  return cp.execFileSync(bin, args, {
    input,
    encoding: 'utf8',
    timeout,
    maxBuffer: 2 * 1024 * 1024,
    stdio: ['pipe', 'pipe', 'ignore'],
  })
}
function resolveReferences(value: unknown, sentinels: Sentinels): Vendor {
  if (
    value &&
    typeof value === 'object' &&
    !Array.isArray(value) &&
    Object.keys(value).length === 1 &&
    typeof (value as { $secret?: unknown }).$secret === 'string'
  ) {
    const sentinel = sentinels[(value as { $secret: string }).$secret]
    if (!sentinel) throw Error('missing credential binding')
    return sentinel
  }
  if (Array.isArray(value)) return value.map((v) => resolveReferences(v, sentinels))
  if (value && typeof value === 'object')
    return Object.fromEntries(
      Object.entries(value).map(([k, v]) => [k, resolveReferences(v, sentinels)]),
    )
  return value
}
function cleanValue(value: Vendor): Record<string, unknown> {
  const out: Record<string, unknown> = {}
  for (const k of [
    'type',
    'key',
    'access',
    'refresh',
    'expires',
    'accountId',
    'email',
    'projectId',
    'methodID',
  ])
    if (
      ['string', 'number'].includes(typeof value[k]) ||
      (['key', 'access', 'refresh'].includes(k) &&
        value[k] &&
        Object.keys(value[k]).length === 1 &&
        typeof value[k].$secret === 'string')
    )
      out[k] = value[k]
  if (value.metadata && typeof value.metadata === 'object') {
    const metadata: Record<string, string> = {}
    for (const key of ['accountID', 'email'])
      if (typeof value.metadata[key] === 'string') metadata[key] = value.metadata[key]
    if (Object.keys(metadata).length) out.metadata = metadata
  }
  return out
}
// The bounded helpers an adapter is handed; never the sandbox's configuration.
const helpers: Helpers = {
  REFRESH,
  FAR_FUTURE,
  hash,
  json,
  reference,
  read,
  atomic,
  safePath,
  command,
  resolveReferences,
  cleanValue,
  parse,
}

export interface Harness {
  id: string
  declaration: Declaration
  definition: Definition
  adapter: Adapter
  store: Declaration['credentials']['store']
  // Where the installed harness's files are; only an installed one has it.
  dir?: string
}

// required is what each declared strategy requires of the adapter, as
// capability.method; a capability's optional refinements are not listed. An
// adapter missing one is refused when its harness is loaded, never discovered
// mid-transaction.
export function required(declaration: Declaration): string[] {
  const d = declaration
  const store = d.credentials.store
  const need: string[] = []
  if (!('none' in d.capture)) {
    need.push('credentials.logins', 'credentials.deliver')
    // A login handoff retires is in no delivered document, so there is
    // nothing to compose for reconsideration.
    if (!store.retire) need.push('credentials.compose')
    // A native store can hand off inside the store instead.
    if (store.strategy === 'file') need.push('credentials.replace')
  }
  if (store.strategy === 'native') {
    need.push('native.export', 'native.import')
    if (!('none' in d.capture)) need.push('native.handoff|credentials.replace')
  }
  if (d.localState.trust.strategy === 'local-state') need.push('localState.prepare')
  if (d.localState.trust.strategy === 'system-layer') need.push('systemTrust.layer')
  if (d.environment.fromSettings) need.push('environment.fromSettings')
  if (d.launch.prompt?.form === 'plugin') need.push('prompt.prepare')
  if (d.launch.resumeNeedsSession) need.push('sessions.has')
  return need
}
// harness assembles one harness from its declaration, save-back definition
// and adapter.
export function harness(
  id: string,
  declaration: Declaration,
  definition: Definition,
  adapter: Adapter,
): Harness {
  const has = (name: string) => {
    const [capability, method] = name.split('.')
    const offered = (adapter as Record<string, Record<string, unknown> | undefined>)[capability]
    return typeof offered?.[method] === 'function'
  }
  const missing = required(declaration).filter((op) => !op.split('|').some(has))
  if (missing.length) throw Error('adapter lacks ' + missing.join(', '))
  return { id, declaration, definition, adapter, store: declaration.credentials.store }
}
// installed reads the harness whose label is metadata, beside its declaration
// and adapter.
export async function installed(id: string, metadata: string): Promise<Harness> {
  const dir = path.dirname(metadata)
  const definition: Definition = JSON.parse(fs.readFileSync(metadata, 'utf8')).harness.saveBack
  const declaration: Declaration = JSON.parse(
    fs.readFileSync(path.join(dir, id + '-harness.json'), 'utf8'),
  )
  const module: { default: Adapter } = await import(
    pathToFileURL(path.join(dir, id + '-adapter.mjs')).href
  )
  return { ...harness(id, declaration, definition, module.default), dir }
}
const native = (h: Harness): boolean => h.store.strategy === 'native'
const credentials = (h: Harness): Credentials => {
  if (!h.adapter.credentials) throw Error('adapter lacks credentials')
  return h.adapter.credentials
}
const logins = (h: Harness, doc: Vendor, p: string): Login[] =>
  credentials(h)
    .logins(doc, p)
    .map((l) => ({ ...l, path: p }))
const token = (h: Harness, l: Login): unknown =>
  h.adapter.credentials?.token ? h.adapter.credentials.token(l) : l.value.key || l.value.access
// A login's account, which tells two of one provider apart.
const account = (value: Vendor): string =>
  value?.accountId || value?.metadata?.accountID || value?.email || ''
// documents are a harness's credential documents: the store's own first.
const documents = (h: Harness): string[] => {
  const own = h.store.document
  return [own, ...h.definition.credentialFiles.filter((p) => p !== own)]
}

// document reads one credential document, or undefined when there is none:
// a missing document holds no logins. The store's own is the CLI's export
// when the store is native; baselineOnly reads the delivered one.
function document(h: Harness, p: string, input: Input): Vendor | undefined {
  const own = p === h.store.document
  if (input.baselineOnly)
    return resolveReferences(
      JSON.parse(
        (input.baseline?.files || []).find((f) => f.path === p)?.content ||
          (own && h.store.empty) ||
          '{}',
      ),
      input.sentinels || {},
    )
  if (own && native(h)) {
    if (!h.adapter.native) throw Error('adapter lacks native')
    // A CLI that is not installed has no store to export.
    try {
      return h.adapter.native.export(helpers)
    } catch (e) {
      if (errno(e) === 'ENOENT') return undefined
      throw e
    }
  }
  try {
    return jsonc(read(p))
  } catch (e) {
    if (errno(e) === 'ENOENT') return undefined
    throw e
  }
}
// Reminting changes a binding's current sentinel before every consumer has
// reread its file/store. Exact aliases remain references to that binding, never
// newly observed secret material. A collision across bindings fails closed.
function knownBindings(input: Pick<Input, 'sentinels' | 'knownSentinels'>): Map<string, string> {
  const known = new Map<string, string>()
  const add = (name: string, value: unknown) => {
    if (typeof value !== 'string' || !value) return
    if (known.has(value) && known.get(value) !== name) throw Error('ambiguous sentinel binding')
    known.set(value, name)
  }
  for (const [name, values] of Object.entries(input.knownSentinels || {}))
    for (const value of values || []) add(name, value)
  for (const [name, value] of Object.entries(input.sentinels || {})) add(name, value)
  return known
}
function previous(h: Harness, input: Input) {
  const definition = h.definition
  const names = knownBindings(input)
  const replace = (value: unknown): unknown => {
    if (typeof value === 'string' && names.has(value)) return reference(names.get(value) ?? '')
    if (Array.isArray(value)) return value.map(replace)
    if (value && typeof value === 'object')
      return Object.fromEntries(Object.entries(value).map(([key, item]) => [key, replace(item)]))
    return value
  }
  const files = (input.baseline?.files || []).map((f) => {
    if (!definition.credentialFiles.includes(f.path)) return f
    try {
      return { ...f, content: json(replace(JSON.parse(f.content))) }
    } catch {
      return f
    }
  })
  const secrets: { envName: string; type: string; host?: string }[] = []
  for (const f of files) {
    if (!definition.credentialFiles.includes(f.path)) continue
    let rows: Login[]
    try {
      rows = logins(h, JSON.parse(f.content), f.path)
    } catch {
      continue
    }
    for (const e of rows) {
      const name = (token(h, e) as { $secret?: unknown } | undefined)?.$secret
      if (typeof name !== 'string' || !name) continue
      const p = definition.providers.find((p) => p.id === e.provider)
      if (!p) continue
      // A login the control plane renews: the vendor's own document is
      // always one, otherwise the delivered placeholder says it is.
      const renewable =
        !!p.oauth &&
        (h.adapter.credentials?.renewable
          ? h.adapter.credentials.renewable(e)
          : e.value.type === 'oauth' &&
            e.value.refresh === REFRESH &&
            e.value.expires === FAR_FUTURE)
      secrets.push({ envName: name, type: renewable ? 'oauth' : 'token', host: p.host })
    }
  }
  return { files, secrets }
}
// Reconsideration combines the immutable selected local entries with the
// current server documents. It never consults the working sandbox's files.
function reconsider(h: Harness, input: Input): Export {
  const { definition } = h
  const store = h.store
  const request = input.reconsider
  if (!request) throw Error('reconsider')
  const selected = new Map(
    request.candidate.credentials
      .filter((c) => !c.keep && request.replaceCredentials.includes(c.envName))
      .map((c) => [c.envName, c]),
  )
  const current = request.current.files || []
  // A replacement login usually keeps the existing delivery reference byte-for-
  // byte, so it is absent from the candidate's file diff. Reconstruct the
  // immutable local projection from delivered provenance plus that diff.
  const localByPath = new Map((request.candidate.baseline?.files || []).map((f) => [f.path, f]))
  for (const change of request.candidate.files || []) {
    if (change.remove) localByPath.delete(change.path)
    else if (change.file) localByPath.set(change.path, change.file)
  }
  const local = [...localByPath.values()]
  const combined: File[] = []
  const virtual: Sentinels = {}
  const found = new Set<string>()
  const envOf = (raw: unknown) => JSON.stringify(raw).match(/"\$secret"\s*:\s*"(\w+)"/)?.[1]
  // A store whose handoff retires the local login keeps no delivered
  // document to reconsider.
  const reconsidered = !store.retire
  const compose = credentials(h).compose
  if (reconsidered && !compose) throw Error('adapter lacks credentials.compose')
  for (const p of definition.credentialFiles) {
    if (!reconsidered || !compose) continue
    const rows = (file: File | undefined): Stored[] =>
      file ? logins(h, JSON.parse(file.content), p) : []
    const byEnv = new Map<string, Stored>()
    for (const e of rows(current.find((f) => f.path === p))) {
      const name = envOf(e.raw)
      if (name) byEnv.set(name, e)
    }
    for (const e of rows(local.find((f) => f.path === p))) {
      const name = envOf(e.raw)
      if (!name || !selected.has(name)) continue
      if (store.single) byEnv.clear()
      byEnv.set(name, e)
      found.add(name)
    }
    if (!byEnv.size) continue
    for (const name of byEnv.keys()) virtual[name] = 'capture-reconsider-' + hash(name)
    combined.push({
      path: p,
      content: json(resolveReferences(compose([...byEnv.values()], p), virtual)),
    })
  }
  if (reconsidered && [...selected.keys()].some((name) => !found.has(name)))
    throw Error('selected credential has no captured reference')
  const out = capture(h, {
    version: 1,
    baselineOnly: true,
    baseline: { files: combined },
    sentinels: virtual,
  })
  if (out.protectedPaths.length || out.diagnostics.length)
    throw Error('current credentials cannot be safely projected')
  out.files = out.files.filter((f) => definition.credentialFiles.includes(f.path))
  // A document the CLI shares with other state (not the store's own) is
  // kept as it is when the projection holds no login for it: it carries the
  // CLI's onboarding, not only a login.
  for (const p of definition.credentialFiles) {
    if (p === store.document || out.files.some((f) => f.path === p)) continue
    const seed = current.find((f) => f.path === p)
    if (seed) out.files.push(seed)
  }
  out.credentials = out.credentials.filter((c) => !selected.has(c.envName))
  out.credentials.push(...selected.values())
  return out
}
// planContext is a provider store's planner's: the shared planning
// machinery (ADR 26-11-06-596 §3).
export function planContext(h: Harness, input: Input, sentinels: Sentinels): PlanContext {
  const { definition } = h
  const before = previous(h, input)
  // The previous save's delivered entries, by the secret their reference
  // names.
  const entries = new Map<string, Vendor>()
  for (const f of before.files) {
    if (f.path !== h.store.document) continue
    let rows: Login[]
    try {
      rows = credentials(h).logins(JSON.parse(f.content), f.path)
    } catch {
      continue
    }
    for (const e of rows) {
      const name = JSON.stringify(e.raw).match(/"\$secret"\s*:\s*"([A-Za-z_][A-Za-z0-9_]*)"/)?.[1]
      if (name) entries.set(name, e.raw)
    }
  }
  const secrets = new Map(before.secrets.map((s) => [s.envName, s]))
  return {
    ...helpers,
    sentinels,
    definition,
    previousEntries: entries,
    previousSecret: (envName) => secrets.get(envName),
    secretName: (prefix, provider) =>
      prefix +
      '_' +
      provider
        .toUpperCase()
        .replace(/[^A-Z0-9]+/g, '_')
        .replace(/^_+|_+$/g, '') +
      '_CREDENTIAL',
    renewal(provider) {
      const oauth = definition.providers.find((p) => p.id === provider)?.oauth
      if (!oauth) return undefined
      const out: Renewal = { tokenUrl: oauth.tokenUrl, clientId: oauth.clientId }
      if (oauth.encoding) out.tokenRequestEncoding = oauth.encoding
      return out
    },
    renewableSecret(renewal, login) {
      const value: NonNullable<PlanItem['value']> = {
        token: login.access,
        refreshToken: login.refresh,
        tokenUrl: renewal.tokenUrl,
        clientId: renewal.clientId,
      }
      if (renewal.tokenRequestEncoding) value.tokenRequestEncoding = renewal.tokenRequestEncoding
      if (Number(login.expires) > 0) value.accessTokenExpiresAt = Number(login.expires)
      return value
    },
    notice(provider, login, again = 'Sign in to it again, or with an API key.') {
      if (!login || login.type !== 'oauth') return undefined
      const expires = Number(login.expires) || 0
      if (expires <= 0 || expires >= FAR_FUTURE) return undefined
      const day = new Date(expires).toISOString().slice(0, 10)
      if (expires <= Date.now())
        return `${provider}'s sign-in expired ${day}, and Discobox cannot renew it. ${again}`
      return `${provider}'s sign-in expires ${day}, and Discobox cannot renew it. Sign in again and save the change after that, or sign in with an API key.`
    },
  }
}
export function capture(h: Harness, input: Input): Export {
  if (input.reconsider) return reconsider(h, input)
  const { id, definition, adapter } = h
  const output: Export = {
    version: 1,
    files: [],
    credentials: [],
    diagnostics: [],
    protectedPaths: [],
  }
  const diagnostic = (p: string, code: string) => {
    output.diagnostics.push({
      path: p,
      code,
      message:
        code === 'partial'
          ? 'Input is incomplete or unreadable; retained locally.'
          : 'Unsupported fields or login retained locally.',
    })
  }
  const protect = (...paths: string[]) => output.protectedPaths.push(...paths)
  const baselineFile = (p: string) =>
    (input.baseline?.files || []).find((f) => f.path === p)?.content
  for (const spec of definition.settings) {
    let content: string | undefined
    try {
      content = input.baselineOnly ? baselineFile(spec.path) : read(spec.path)
      if (content === undefined) continue
      const normalize = (body: string) => {
        // The vendor's own bookkeeping in a settings file is not user intent.
        if (adapter.settings?.normalize) body = adapter.settings.normalize(spec.path, body)
        // The bundled harness settings explain their editor in `about`.
        // Only this known metadata path and string field are descriptive;
        // Other ordinary preferences remain intact.
        if (spec.path === `.config/discobox/${id}-harness.json`) {
          const settings = JSON.parse(body)
          if (
            settings &&
            typeof settings === 'object' &&
            !Array.isArray(settings) &&
            typeof settings.about === 'string'
          )
            delete settings.about
          body = JSON.stringify(settings)
        }
        return project(body, spec)
      }
      const got = normalize(content)
      // Known credential/local exclusions are normalization, not warnings.
      // Their mere presence must not create a perpetual pending candidate.
      // Creating a vendor state file containing only changelog/cache fields is
      // not a portable settings edit. An empty projection is meaningful only
      // when it clears recognized settings from the delivered baseline.
      if (got.empty) {
        const baseline = baselineFile(spec.path)
        if (input.baselineOnly || baseline === undefined || normalize(baseline).empty) continue
      }
      output.files.push({ path: spec.path, content: got.content, createOnly: !!spec.createOnly })
    } catch (e) {
      if (errno(e) !== 'ENOENT') diagnostic(spec.path, 'partial')
    }
  }
  // The logins in every credential document. One the store's own cannot be
  // read protects them all and ends the export; one in another document
  // (shared with the CLI's other state) protects that document alone.
  const p = h.store.document
  const docs = new Map<string, Vendor>()
  const source: Login[] = []
  for (const path of documents(h)) {
    try {
      const doc = document(h, path, input)
      if (doc === undefined) continue
      source.push(...logins(h, doc, path))
      docs.set(path, doc)
    } catch {
      diagnostic(path, 'partial')
      if (path === p) {
        protect(...definition.credentialFiles)
        return output
      }
      protect(path)
    }
  }
  const known = knownBindings(input)
  const currentSentinels: Sentinels = { ...input.sentinels }
  for (const [value, name] of known) if (!currentSentinels[name]) currentSentinels[name] = value
  const normalizeAliases = (value: unknown): unknown => {
    if (typeof value === 'string' && known.has(value))
      return currentSentinels[known.get(value) ?? '']
    if (Array.isArray(value)) return value.map(normalizeAliases)
    if (value && typeof value === 'object')
      return Object.fromEntries(
        Object.entries(value).map(([key, item]) => [key, normalizeAliases(item)]),
      )
    return value
  }
  const reading = adapter.credentials
  const accepted: Accepted[] = []
  for (const e of source) {
    const prov = definition.providers.find((p) => p.id === e.provider),
      spent = token(h, e)
    // A login the CLI signed out of leaves nothing to preserve; the file
    // installer restores delivery.
    if (reading?.signedOut && reading.signedOut(e, spent)) continue
    if (prov?.manualRoutes && !known.has(spent as string)) {
      diagnostic(p, 'endpoint-policy')
      protect(...definition.credentialFiles)
      continue
    }
    if (
      !prov ||
      typeof spent !== 'string' ||
      !spent ||
      spent.startsWith('!') ||
      spent.includes('{{') ||
      spent.startsWith('discobox-') ||
      e.value.env ||
      e.value.enterpriseUrl ||
      e.value.apiEndpoint ||
      e.value.metadata?.enterpriseUrl ||
      !!(reading?.unsupported && reading.unsupported(e))
    ) {
      diagnostic(p, 'unsupported')
      protect(...definition.credentialFiles)
      continue
    }
    const knownName = known.get(spent)
    if (
      knownName &&
      knownName !== prov.envName &&
      !(prov.multipleAccounts && knownName.startsWith(prov.envName + '_'))
    ) {
      diagnostic(p, 'unsupported')
      protect(...definition.credentialFiles)
      continue
    }
    accepted.push({ ...e, prov, token: spent, knownName })
  }
  let plans: PlanItem[] = []
  if (reading?.plan) {
    // A store of several providers' logins: the adapter decides each
    // login's secret, kept or new.
    // The planner reads each login's values as delivery can carry them,
    // with every alias of a known sentinel made the current one.
    const logins = accepted.map((e) => ({
      ...e,
      value: normalizeAliases(cleanValue(e.value)) as Vendor,
    }))
    const result = reading.plan(logins, planContext(h, input, currentSentinels))
    plans = result.plan
    if (result.skipped.length) {
      diagnostic(p, 'unsupported')
      protect(...definition.credentialFiles)
    }
  } else
    for (const e of accepted) {
      const envName = e.prov.envName
      const item: PlanItem = {
        provider: e.provider,
        envName,
        type: e.prov.types[0],
        kept: !!e.knownName,
      }
      try {
        // A login the control plane renews is the vendor's to describe;
        // anything else is its token, delivered as a reference.
        const renewed = reading?.renew && reading.renew(e, docs.get(e.path ?? p), envName)
        if (renewed) {
          item.value = renewed.value
          item.entry = renewed.entry
        } else {
          item.type = 'token'
          item.value = { token: e.token }
          item.entry = reference(envName)
        }
        plans.push(item)
      } catch {
        diagnostic(p, 'partial')
        protect(...definition.credentialFiles)
      }
    }
  const planned: Planned[] = []
  for (const item of plans) {
    const e = accepted.find(
      (e) =>
        e.provider === item.provider &&
        (item.kept ? e.knownName === item.envName : item.value?.token === e.token),
    )
    if (!e) continue
    const keep = !!e.knownName || !!input.baselineOnly
    const credential: Credential = {
      provider: item.provider,
      envName: item.envName,
      type: item.type,
      localId: e.localId,
      generation: hash(e.raw),
      account: account(e.value),
      keep,
    }
    if (!keep) credential.value = item.value
    output.credentials.push(credential)
    planned.push({ ...item, source: e })
  }
  if (planned.length) output.files.push(...credentials(h).deliver(planned))
  output.protectedPaths = [...new Set(output.protectedPaths)]
  return output
}
// live reports whether the CLI runs in this home: a native store is in use,
// and replacing a login under it would race the CLI.
function live(h: Harness): boolean {
  const bin = h.declaration.install.executable
  for (const d of fs.readdirSync('/proc'))
    if (/^\d+$/.test(d) && +d !== process.pid)
      try {
        if (
          !fs
            .readFileSync('/proc/' + d + '/environ', 'utf8')
            .split('\0')
            .includes('HOME=' + process.env.HOME)
        )
          continue
        const args = fs.readFileSync('/proc/' + d + '/cmdline', 'utf8').split('\0')
        if (args.some((a) => path.basename(a) === bin)) return true
      } catch {}
  return false
}
// handoff replaces each saved login, in the document that holds it, with the
// one the save delivers (or removes it, for a store that retires logins),
// only while it is still the login that was saved.
export function handoff(h: Harness, input: Input): { state: HandoffState } {
  const { adapter, store } = h
  const finish = (state: HandoffState) => ({ state })
  const pending = (input.credentials || []).filter((c) => !c.keep)
  if (!pending.length) return finish('applied')
  if (native(h) && live(h)) return finish('retryable-failure')
  // Every credential document, as it is now; a missing one holds no logins.
  const docs = new Map<string, Vendor>()
  const reload = (): boolean => {
    docs.clear()
    for (const p of documents(h)) {
      try {
        docs.set(p, document(h, p, { baselineOnly: false }) ?? {})
      } catch {
        return false
      }
    }
    return true
  }
  if (!reload()) return finish('retryable-failure')
  const changed = new Set<string>()
  for (const c of pending) {
    // The document holding this login, by what names it there. One no
    // document holds any more was in the document the save delivers it in.
    const delivers = (p: string) => {
      const file = (input.files || []).find((f) => f.path === p)
      if (!file) return false
      try {
        return logins(h, JSON.parse(file.content), p).some((l) => l.provider === c.provider)
      } catch {
        return false
      }
    }
    const p =
      documents(h).find((p) => logins(h, docs.get(p), p).some((l) => l.localId === c.localId)) ??
      documents(h).find(delivers) ??
      store.document
    let delivered: Vendor
    if (!store.retire) {
      const targetFile = (input.files || []).find((f) => f.path === p)
      if (!targetFile) return finish('retryable-failure')
      const target = resolveReferences(JSON.parse(targetFile.content), input.sentinels || {})
      // The delivered login of the same provider: of the same account where
      // the provider keeps several side by side.
      const several = h.definition.providers.find((p) => p.id === c.provider)?.multipleAccounts
      delivered = logins(h, target, p).find(
        (l) => l.provider === c.provider && (!several || account(l.value) === (c.account ?? '')),
      )?.raw
      if (delivered === undefined) return finish('retryable-failure')
    }
    if (adapter.native?.handoff) {
      // A native store the adapter replaces a login in, journaled.
      let state: HandoffState
      try {
        state = adapter.native.handoff(input, c, delivered, docs.get(p), helpers)
      } catch {
        return finish('retryable-failure')
      }
      if (state !== 'applied') return finish(state)
      if (!reload()) return finish('retryable-failure')
      continue
    }
    const current = logins(h, docs.get(p), p).find((l) => l.localId === c.localId)
    if (!current) {
      // A retired login already gone is retired.
      if (store.retire) continue
      return finish('local-conflict')
    }
    if (!store.retire && hash(current.raw) === hash(delivered)) continue
    if (hash(current.raw) !== c.generation) return finish('local-conflict')
    const replace = credentials(h).replace
    if (!replace) throw Error('adapter lacks credentials.replace')
    docs.set(p, replace(docs.get(p), p, c, delivered, current, helpers))
    changed.add(p)
  }
  if (!native(h)) for (const p of changed) atomic(p, json(docs.get(p)))
  return finish('applied')
}
// guard reports whether the delivered document may be imported into the
// native store: there is no store yet, or every login in the document is one
// Discobox delivered, so importing it replaces no local login.
export function guard(h: Harness): boolean {
  const { definition } = h
  try {
    fs.statSync(safePath(h.store.database ?? ''))
  } catch (e) {
    if (errno(e) === 'ENOENT') return true
    throw e
  }
  const p = h.store.document
  let delivered: string
  try {
    delivered = read(p)
  } catch (e) {
    if (errno(e) === 'ENOENT') return false
    throw e
  }
  // This user-readable context belongs only to launcher convergence. Capture
  // candidates never read it: their Keep authority comes from private input.
  let context: { sentinels: Sentinels; knownSentinels: Record<string, string[]> } = {
    sentinels: {},
    knownSentinels: {},
  }
  try {
    const raw = read('.config/discobox/harness-sentinels.json')
    if (Buffer.byteLength(raw) > 256 * 1024) return false
    context = JSON.parse(raw)
    if (context && context.knownSentinels == null) context.knownSentinels = {}
    const object = (x: unknown) => !!x && typeof x === 'object' && !Array.isArray(x)
    if (!object(context) || !object(context.sentinels) || !object(context.knownSentinels))
      return false
    if (
      Object.keys(context.sentinels).length > 128 ||
      Object.keys(context.knownSentinels).length > 128
    )
      return false
    if (Object.values(context.sentinels).some((v) => typeof v !== 'string' || !v)) return false
    if (
      Object.values(context.knownSentinels).some(
        (v) => !Array.isArray(v) || v.length > 128 || v.some((s) => typeof s !== 'string' || !s),
      )
    )
      return false
    knownBindings(context) // Reject alias collisions between bindings.
  } catch (err) {
    if (errno(err) !== 'ENOENT') return false
  }
  const doc = JSON.parse(delivered),
    sentinels: Sentinels = {},
    aliases: Record<string, string[]> = {}
  const allowed = (spec: Definition['providers'][number], name: string) =>
    name === spec.envName ||
    (spec.multipleAccounts &&
      name.startsWith(spec.envName + '_') &&
      /^(?:[2-9]|[1-9][0-9]+)$/.test(name.slice(spec.envName.length + 1)))
  for (const e of logins(h, doc, p)) {
    const spec = definition.providers.find((p) => p.id === e.provider)
    if (!spec) return false
    const value = token(h, e)
    let name = Object.keys(context.sentinels).find(
      (name) =>
        allowed(spec, name) &&
        (context.sentinels[name] === value ||
          (context.knownSentinels[name] || []).includes(value as string)),
    )
    if (!name) {
      name = spec.envName
      for (let n = 2; sentinels[name]; n++) name = spec.envName + '_' + n
      sentinels[name] = value as string
    } else {
      if (sentinels[name]) return false
      sentinels[name] = context.sentinels[name]
      aliases[name] = context.knownSentinels[name] || []
    }
  }
  const result = capture(h, {
    baseline: { files: [{ path: p, content: delivered }] },
    sentinels,
    knownSentinels: aliases,
  })
  return !result.protectedPaths.length && result.credentials.every((c) => c.keep)
}
// prepare runs before the CLI, under the capture lock, in its working
// directory: local trust and onboarding, the guarded import of a delivered
// login into a native store, and environment derived from the harness's own
// settings, which it returns for the launcher to export. Everything it runs is
// unbounded, as the launcher's steps always were.
export function prepare(h: Harness): string {
  const { declaration: d, adapter } = h
  const context: PrepareContext = {
    ...helpers,
    command: (bin, args, input, options) => command(bin, args, input, { timeout: 0, ...options }),
    cwd: process.cwd(),
    store: h.store,
  }
  if (d.localState.trust.strategy === 'local-state') {
    if (!adapter.localState) throw Error('adapter lacks localState')
    adapter.localState.prepare(context)
  }
  if (native(h)) {
    if (!adapter.native) throw Error('adapter lacks native')
    // A store that cannot be shown to hold only what Discobox delivered is
    // left as it is: a local login is never replaced by an older document.
    let importing = false
    try {
      importing = (!adapter.native.importWanted || adapter.native.importWanted(context)) && guard(h)
    } catch {}
    if (importing)
      try {
        adapter.native.import(context)
      } catch {
        process.stderr.write('discobox: ' + h.store.importFailure + '\n')
      }
  }
  const env: Record<string, string> = {}
  if (d.environment.fromSettings) {
    let settings: Vendor
    try {
      settings = JSON.parse(read(d.environment.fromSettings))
    } catch {}
    if (!adapter.environment) throw Error('adapter lacks environment')
    Object.assign(env, adapter.environment.fromSettings(settings))
  }
  return environmentAssignments(env)
}

export function prompt(h: Harness, text: string): string {
  if (!h.adapter.prompt) throw Error('adapter lacks prompt')
  return environmentAssignments(h.adapter.prompt.prepare(text))
}

function environmentAssignments(env: Record<string, string>): string {
  let out = ''
  for (const [name, value] of Object.entries(env)) {
    if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(name) || /[\n\0]/.test(value)) throw Error('environment')
    out += name + '=' + value + '\n'
  }
  return out
}
// session reports whether a relaunch has a session to resume in the working
// directory (launch.resumeNeedsSession). It reads only the CLI's own state,
// so it takes no lock.
export function session(h: Harness): boolean {
  if (!h.adapter.sessions) throw Error('adapter lacks sessions')
  return h.adapter.sessions.has({
    ...helpers,
    command,
    cwd: process.cwd(),
    store: h.store,
  })
}
// trust rewrites the CLI's system layer, as root, to trust cwd beside every
// folder it already trusts, from the baseline the layer was installed from.
// The caller holds the layer's lock.
export function trust(h: Harness, cwd: string): void {
  const t = h.declaration.localState.trust
  const layer = t.layer ?? ''
  const policy = (h.declaration.settings.policy || []).find((p) => p.path === layer)
  if (!policy || !h.dir || !h.adapter.systemTrust) throw Error('trust')
  const baseline = fs.readFileSync(
    path.join(h.dir, h.id + '-system-config' + path.extname(policy.asset)),
    'utf8',
  )
  const previous = fs.existsSync(layer) ? fs.readFileSync(layer, 'utf8') : undefined
  const content = h.adapter.systemTrust.layer({
    ...helpers,
    previous,
    baseline,
    cwd: fs.realpathSync(cwd),
  })
  if (previous !== content) {
    const temporary = layer + '.tmp'
    fs.writeFileSync(temporary, content, { mode: 0o644 })
    fs.renameSync(temporary, layer)
  }
}
export { errno, helpers, resolveReferences }
