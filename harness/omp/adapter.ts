// omp's vendor operations for the shared runtime (harness/runtime). See
// DESIGN.md beside this file.
//
// omp keeps its logins in its own database (.omp/agent/agent.db), several
// accounts of one provider side by side. What a harness config delivers is
// omp's own interchange format, `omp auth export` with each secret a
// reference, which the launcher imports through `omp auth import`.

import crypto from 'node:crypto'
import fs from 'node:fs'
import { StringDecoder } from 'node:string_decoder'

import os from 'node:os'

import path from 'node:path'

import type { Adapter, Plan, PlanContext, PlanItem, Vendor } from '../runtime/types.ts'

// A planned secret, and the label omp shows its login by.
type Planned = PlanItem & { label: string }

// planSecrets decides each login's secret: kept, replaced in place for the same
// account, or the provider's next free name. The planning machinery is the
// runtime's (ctx); what is omp's is that one provider holds several
// accounts, told apart by accountId and email.
export function planSecrets(exported: Vendor, ctx: PlanContext): Plan {
  // Which secret each credential is. omp keeps several accounts of one
  // provider side by side, and exports them in whatever order its store
  // holds them, which a sign-in replacing one can change — so a position
  // in the export names nothing. Three passes, each taking only names the
  // ones before it left:
  //   1. A credential still holding the sentinel delivered for a
  //      previous secret is that secret, kept.
  //   2. A new credential for an account a previous secret held — the
  //      same provider, accountId and email — replaces that secret in
  //      place.
  //   3. Anything else takes the provider's lowest free name: the first
  //      account OMP_<PROVIDER>_CREDENTIAL, the next _2.
  const identity = (provider: string, credential: Vendor) =>
    credential && (credential.accountId || credential.email)
      ? JSON.stringify([provider, credential.accountId || '', credential.email || ''])
      : ''
  const sentinels = new Map<string, string>()
  for (const name of ctx.previousEntries.keys()) {
    const sentinel = ctx.sentinels[name]
    if (sentinel) sentinels.set(sentinel, name)
  }
  const credentials: {
    provider: string
    value: Vendor
    material: string
    envName?: string
    kept?: boolean
  }[] = []
  for (const item of Array.isArray(exported.credentials) ? exported.credentials : []) {
    const provider = item && item.provider
    const value = item && item.credential
    if (typeof provider !== 'string' || !provider || !value || typeof value !== 'object') continue
    const material =
      value.type === 'api_key' ? value.key : value.type === 'oauth' ? value.access : undefined
    if (typeof material !== 'string' || !material) continue
    credentials.push({ provider, value, material })
  }
  const taken = new Set<string>()
  for (const c of credentials) {
    const name = sentinels.get(c.material)
    if (name && !taken.has(name)) {
      c.envName = name
      c.kept = true
      taken.add(name)
    }
  }
  for (const c of credentials) {
    // A sentinel no secret claimed is a copy of one already kept, and
    // a sentinel is never captured as a credential's value.
    if (c.envName || sentinels.has(c.material)) continue
    const id = identity(c.provider, c.value)
    if (!id) continue
    for (const [name, entry] of ctx.previousEntries) {
      if (!taken.has(name) && identity(entry.provider, entry.credential) === id) {
        c.envName = name
        taken.add(name)
        break
      }
    }
  }
  for (const c of credentials) {
    if (c.envName || sentinels.has(c.material)) continue
    const base = ctx.secretName('OMP', c.provider)
    let name = base
    for (let n = 2; taken.has(name); n++) name = `${base}_${n}`
    c.envName = name
    taken.add(name)
  }

  const plan: Planned[] = []
  for (const { provider, value, envName, kept } of credentials) {
    if (!envName) continue
    const label = value.email ? `omp: ${provider} (${value.email})` : `omp: ${provider}`
    if (kept) {
      const entry = ctx.previousEntries.get(envName)
      const type = ctx.previousSecret(envName)?.type || 'token'
      plan.push({
        envName,
        provider,
        label,
        kept: true,
        type,
        entry,
        notice: type === 'token' ? ctx.notice(provider, entry.credential) : undefined,
      })
      continue
    }
    // Explicit JSON data binds this credential to its sandbox sentinel.
    const reference = ctx.reference(envName)
    const planned: Planned = { envName, provider, label, kept: false, type: '' }
    if (value.type === 'api_key') {
      planned.type = 'token'
      planned.value = { token: value.key }
      planned.entry = { provider, credential: { ...value, key: reference } }
    } else {
      const renewal = ctx.renewal(provider)
      if (renewal && value.refresh && value.refresh !== value.access) {
        planned.type = 'oauth'
        planned.value = ctx.renewableSecret(renewal, value)
        // The refresh token stays in the control plane, so a refresh
        // from inside a sandbox could not succeed — and does not need
        // to, since a sentinel does not go stale.
        planned.entry = {
          provider,
          credential: {
            ...value,
            access: reference,
            refresh: ctx.REFRESH,
            expires: ctx.FAR_FUTURE,
          },
        }
      } else {
        planned.type = 'token'
        planned.value = { token: value.access }
        // A provider that authenticates with the refresh field itself
        // (GitHub Copilot stores its token in both) gets the sentinel
        // there too; a real refresh token becomes the placeholder.
        planned.entry = {
          provider,
          credential: {
            ...value,
            access: reference,
            refresh: value.refresh === value.access ? reference : ctx.REFRESH,
          },
        }
        planned.notice = ctx.notice(provider, value)
      }
    }
    plan.push(planned)
  }
  return { plan, skipped: [] }
}

const DELIVERED = '.config/discobox/omp-credentials.json'

export default {
  // omp keeps a session as a *.jsonl file in a directory of the sessions root
  // named for the cwd. The names have changed across releases and omp moves old
  // ones forward, so the file is found by its session header instead
  // (`"type":"session"`, after a title record), which names the cwd it ran in,
  // and `--continue` takes only this directory's. It also passes over a session
  // another client started (its header names an `origin`) and one that is
  // empty: omp writes a header-only file for `/new` and before a first prompt is
  // answered, and `--continue` takes a session only once it has a title, a
  // reply, or a user message with text. The root is sessions/ under
  // PI_CODING_AGENT_DIR when that is set, else $XDG_DATA_HOME/omp/sessions when
  // that directory's omp/ exists, else ~/.omp/agent/sessions (omp 19.4.9).
  sessions: {
    has({ cwd }) {
      const xdg = process.env.XDG_DATA_HOME
        ? path.join(process.env.XDG_DATA_HOME, 'omp')
        : undefined
      const root = process.env.PI_CODING_AGENT_DIR
        ? path.join(path.resolve(process.env.PI_CODING_AGENT_DIR), 'sessions')
        : xdg && fs.existsSync(xdg)
          ? path.join(xdg, 'sessions')
          : path.join(os.homedir(), '.omp', 'agent', 'sessions')
      const hasText = (content: unknown) =>
        typeof content === 'string'
          ? content.trim() !== ''
          : Array.isArray(content) &&
            content.some((part) => part && typeof part.text === 'string' && part.text.trim() !== '')
      // Calls visit with each record of file in turn until visit returns a result.
      function scan(file: string, visit: (record: Vendor) => boolean | undefined) {
        const fd = fs.openSync(file, 'r')
        try {
          const chunk = Buffer.alloc(1 << 20)
          const decoder = new StringDecoder('utf8')
          let rest = ''
          for (;;) {
            const n = fs.readSync(fd, chunk, 0, chunk.length, null)
            const lines = (
              rest + (n === 0 ? decoder.end() : decoder.write(chunk.subarray(0, n)))
            ).split('\n')
            rest = n === 0 ? '' : (lines.pop() ?? '')
            for (const line of lines) {
              let record
              try {
                record = JSON.parse(line)
              } catch {
                continue
              }
              const result = visit(record)
              if (result !== undefined) return result
            }
            if (n === 0) return undefined
          }
        } finally {
          fs.closeSync(fd)
        }
      }
      // The title record comes before the header, so what the session holds is
      // noted as it goes and decided once the header has been read.
      function resumable(file: string) {
        let header: Vendor
        let held = false
        try {
          return (
            scan(file, (record) => {
              if (record.type === 'session' && header === undefined) {
                header = record
                if (record.cwd !== cwd || record.origin !== undefined) return false
              }
              if (
                record.type === 'title' &&
                typeof record.title === 'string' &&
                record.title.trim() !== ''
              )
                held = true
              const message = record.type === 'message' ? record.message : undefined
              if (
                message &&
                (message.role === 'assistant' ||
                  (message.role === 'user' && hasText(message.content)))
              )
                held = true
              return header !== undefined && held ? true : undefined
            }) === true
          )
        } catch {
          return false
        }
      }
      function list(dir: string): fs.Dirent[] {
        try {
          return fs.readdirSync(dir, { withFileTypes: true })
        } catch {
          return []
        }
      }
      const found = list(root).some(
        (bucket) =>
          bucket.isDirectory() &&
          list(path.join(root, bucket.name)).some(
            (entry) =>
              entry.isFile() &&
              entry.name.endsWith('.jsonl') &&
              resumable(path.join(root, bucket.name, entry.name)),
          ),
      )
      return found
    },
  },

  credentials: {
    logins: (doc) =>
      (doc.credentials || []).map((e: Vendor) => ({
        provider: e.provider,
        value: e.credential,
        localId: JSON.stringify([
          e.provider,
          e.credential?.accountId || '',
          e.credential?.email || '',
        ]),
        raw: e,
      })),
    plan(logins, ctx) {
      const result = planSecrets(
        {
          version: 1,
          credentials: logins.map((e) => ({ provider: e.provider, credential: e.value })),
        },
        ctx,
      )
      for (const item of result.plan)
        item.entry = {
          provider: item.provider,
          credential: ctx.cleanValue(item.entry.credential),
        }
      return result
    },
    deliver: (planned) => [
      {
        path: DELIVERED,
        content:
          JSON.stringify({ version: 1, credentials: planned.map((t) => t.entry) }, null, 2) + '\n',
      },
    ],
    compose: (stored) => ({ version: 1, credentials: stored.map((e) => e.raw) }),
    // Handoff imports the delivered login into omp's store, which replaces
    // the same account's.
    replace(doc, _path, _c, delivered, _current, ctx) {
      const temp = ctx.safePath(
        '.config/discobox/capture-import-' + crypto.randomBytes(8).toString('hex') + '.json',
      )
      try {
        fs.writeFileSync(temp, ctx.json({ version: 1, credentials: [delivered] }), {
          mode: 0o600,
          flag: 'wx',
        })
        ctx.command('omp', ['auth', 'import', temp], '')
      } finally {
        try {
          fs.unlinkSync(temp)
        } catch {}
      }
      return doc
    },
  },

  native: {
    export: (ctx) => JSON.parse(ctx.command('omp', ['auth', 'export'], '')),
    // Only a delivered document is imported; a local login is never replaced
    // by an older one (the runtime's guard), and the acknowledged handoff
    // owns that transition.
    importWanted(ctx) {
      try {
        return fs.statSync(ctx.safePath(DELIVERED)).size > 0
      } catch {
        return false
      }
    },
    import(ctx) {
      ctx.command('omp', ['auth', 'import', ctx.safePath(DELIVERED)], '')
    },
  },
} satisfies Adapter
