// pi's vendor operations for the shared runtime (harness/runtime). See
// DESIGN.md beside this file.
//
// pi keeps every provider's login in .pi/agent/auth.json, one entry per
// provider, as an API key or an OAuth login. Background save-back makes each
// a secret of its own (planSecrets, below).

import fs from 'node:fs'

import os from 'node:os'

import path from 'node:path'

import type { Adapter, Plan, PlanContext, PlanItem, Vendor } from '../runtime/types.ts'

// planSecrets decides each login's secret: kept, when it still holds the
// sentinel delivered for a previous one, or new. The planning machinery is
// the runtime's (ctx); what is pi's is which logins can be saved, and a
// Copilot login's exchange.
export function planSecrets(auth: Vendor, ctx: PlanContext): Plan {
  const copilotAccess = 'discobox-copilot-token-is-exchanged-in-the-sandbox'

  // copilotHost is the GitHub API host a Copilot login's GitHub token is
  // exchanged at, and so the one host its secret is sent to:
  // api.github.com, or api.<domain> for GitHub Enterprise.
  const copilotHost = (credential: Vendor) => {
    const domain =
      typeof credential.enterpriseUrl === 'string' && credential.enterpriseUrl
        ? credential.enterpriseUrl.replace(/^[a-z]+:\/\//i, '').replace(/\/.*$/, '')
        : 'github.com'
    return `api.${domain}`
  }

  const plan: PlanItem[] = []
  const skipped: string[] = []
  for (const provider of Object.keys(auth).sort()) {
    const value = auth[provider]
    if (!value || typeof value !== 'object') continue
    const copilot = provider === 'github-copilot' && value.type === 'oauth'
    // What the secret is: an API key, an OAuth login's access token, or
    // a Copilot login's GitHub token, which pi keeps as its refresh
    // token.
    const material =
      value.type === 'api_key'
        ? value.key
        : copilot
          ? value.refresh
          : value.type === 'oauth'
            ? value.access
            : undefined
    if (typeof material !== 'string' || !material) {
      // A sign-in with no key or token of its own — Bedrock's AWS
      // profile or credential chain — uses credentials this machine
      // keeps, which no sandbox has.
      skipped.push(
        `${provider} has no key or token of its own (it uses credentials kept on the machine pi runs on), so it is not kept. Sign in to it with a key instead.`,
      )
      continue
    }
    const envName = ctx.secretName('PI', provider)
    const sentinel = ctx.sentinels[envName]
    const previous = ctx.previousEntries.get(envName)
    if (sentinel && material === sentinel && previous !== undefined) {
      const secret = ctx.previousSecret(envName) || {}
      const type = secret.type || 'token'
      const item: PlanItem = { envName, provider, kept: true, type, entry: previous }
      if (secret.host) item.host = secret.host
      if (type === 'token' && !copilot) item.notice = ctx.notice(provider, previous)
      plan.push(item)
      continue
    }
    if (value.type === 'api_key' && material.startsWith('!')) {
      skipped.push(
        `${provider}'s key is a command (${material.split(/\s/)[0]}…), which runs where pi runs, so it is not kept. Sign in with the key itself.`,
      )
      continue
    }
    if (provider === 'openai-codex' && value.type === 'oauth') {
      skipped.push(
        `openai-codex (a ChatGPT subscription) is not kept: pi reads the account from the sign-in's own token, which Discobox never hands a sandbox. Sign in to OpenAI with an API key instead.`,
      )
      continue
    }
    // Explicit JSON data binds this credential to its sandbox sentinel.
    const reference = ctx.reference(envName)
    const item: PlanItem = { envName, provider, kept: false, type: '' }
    if (value.type === 'api_key') {
      item.type = 'token'
      item.value = { token: value.key }
      item.entry = { ...value, key: reference }
    } else if (copilot) {
      // The GitHub token alone is the secret, bound to the one host it
      // is exchanged at. The Copilot token it buys lasts half an hour,
      // so pi exchanges the sentinel for a fresh one inside the
      // sandbox, through the proxy, before its first request.
      item.type = 'token'
      item.host = copilotHost(value)
      item.value = { token: value.refresh }
      item.entry = {
        ...value,
        access: copilotAccess,
        refresh: reference,
        expires: 0,
      }
    } else if (value.type === 'oauth') {
      const renewal = ctx.renewal(provider)
      if (renewal && value.refresh && value.refresh !== value.access) {
        item.type = 'oauth'
        item.value = ctx.renewableSecret(renewal, value)
        // The refresh token stays in the control plane, so a refresh
        // from inside a sandbox could not succeed — and does not need
        // to, since a sentinel does not go stale.
        item.entry = {
          ...value,
          access: reference,
          refresh: ctx.REFRESH,
          expires: ctx.FAR_FUTURE,
        }
      } else {
        item.type = 'token'
        item.value = { token: value.access }
        item.entry = {
          ...value,
          access: reference,
          refresh:
            value.refresh === value.access
              ? reference
              : value.refresh
                ? ctx.REFRESH
                : value.refresh,
        }
        item.notice = ctx.notice(provider, value)
      }
    } else {
      continue
    }
    plan.push(item)
  }
  return { plan, skipped }
}

const AUTH = '.pi/agent/auth.json'

export default {
  // pi writes a session file, *.jsonl, once it holds a message, and its first
  // line is the session header, naming the cwd it ran in. `--continue` looks in
  // the session directory PI_CODING_AGENT_SESSION_DIR names, else the
  // `sessionDir` setting (the project's .pi/settings.json over the agent
  // directory's settings.json), and takes a session there whose header names
  // this directory. Without either it looks in sessions/--<this directory, its
  // leading separator dropped and every other separator and colon made "-">--/
  // under the agent directory (PI_CODING_AGENT_DIR, else ~/.pi/agent), and takes
  // any session there (pi 1.8.0).
  sessions: {
    has({ cwd }) {
      const expand = (p: string) =>
        p === '~' ? os.homedir() : p.startsWith('~/') ? path.join(os.homedir(), p.slice(2)) : p
      const agentDir = path.resolve(
        expand(process.env.PI_CODING_AGENT_DIR || path.join(os.homedir(), '.pi', 'agent')),
      )
      function setting(file: string) {
        try {
          const dir = JSON.parse(fs.readFileSync(file, 'utf8')).sessionDir
          return typeof dir === 'string' && dir !== '' ? dir : undefined
        } catch {
          return undefined
        }
      }
      const configured =
        process.env.PI_CODING_AGENT_SESSION_DIR ||
        setting(path.join(cwd, '.pi', 'settings.json')) ||
        setting(path.join(agentDir, 'settings.json'))
      const own = path.join(
        agentDir,
        'sessions',
        '--' + cwd.replace(/^[/\\]/, '').replace(/[/\\:]/g, '-') + '--',
      )
      const dir = configured ? path.resolve(expand(configured)) : own
      // The default directory holds this cwd alone; any other is matched by header.
      const filter = dir !== own
      function header(file: string) {
        try {
          const fd = fs.openSync(file, 'r')
          const chunk = Buffer.alloc(65536)
          const n = fs.readSync(fd, chunk, 0, chunk.length, 0)
          fs.closeSync(fd)
          const record = JSON.parse(chunk.subarray(0, n).toString('utf8').split('\n', 1)[0])
          return record.type === 'session' ? record : undefined
        } catch {
          return undefined
        }
      }
      let files: string[]
      try {
        files = fs.readdirSync(dir).filter((name) => name.endsWith('.jsonl'))
      } catch {
        files = []
      }
      const found = files.some((name) => {
        const record = header(path.join(dir, name))
        return record !== undefined && (!filter || record.cwd === cwd)
      })
      return found
    },
  },

  credentials: {
    logins: (doc) =>
      Object.entries(doc).map(([provider, value]) => ({
        provider,
        value,
        localId: provider,
        raw: value,
      })),
    // A Copilot login's secret is its GitHub token, which pi keeps as the
    // refresh token.
    token: (l) =>
      l.provider === 'github-copilot' && l.value.type === 'oauth'
        ? l.value.refresh
        : l.value.key || l.value.access,
    // pi reads a ChatGPT subscription's account from the sign-in's own token,
    // which no sandbox is given.
    unsupported: (l) => l.provider === 'openai-codex' && l.value.type === 'oauth',
    plan(logins, ctx) {
      const result = planSecrets(Object.fromEntries(logins.map((e) => [e.provider, e.value])), ctx)
      for (const item of result.plan) item.entry = ctx.cleanValue(item.entry)
      return result
    },
    deliver: (planned) => [
      {
        path: AUTH,
        content:
          JSON.stringify(Object.fromEntries(planned.map((t) => [t.provider, t.entry])), null, 2) +
          '\n',
      },
    ],
    compose: (stored) => Object.fromEntries(stored.map((e) => [e.provider, e.raw])),
    replace(doc, _path, c, delivered) {
      doc[c.localId] = delivered
      return doc
    },
  },

  settings: {
    // pi's first-run release marker is bookkeeping, not user intent.
    normalize(path, body) {
      if (path !== '.pi/agent/settings.json') return body
      const settings = JSON.parse(body)
      if (settings && typeof settings === 'object' && !Array.isArray(settings))
        delete settings.lastChangelogVersion
      return JSON.stringify(settings)
    },
  },
} satisfies Adapter
