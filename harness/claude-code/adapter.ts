// Claude Code's vendor operations for the shared runtime (harness/runtime).
// See DESIGN.md beside this file.
//
// Claude Code keeps a subscription login in .claude/.credentials.json
// (claudeAiOauth) and an API key in .claude.json (primaryApiKey), the same
// file that holds its onboarding and folder trust.
import fs from 'node:fs'
import path from 'node:path'

import type { Adapter, File, OAuth, Provider, Vendor } from '../runtime/types.ts'

const LOCAL_STATE = '.claude.json'

// A subscription login as the control plane saves it.
export interface Login {
  token: string
  refreshToken: string
  tokenUrl: string
  clientId: string
  accessTokenExpiresAt?: number
  scopes?: string[]
  subscriptionType?: string
}

// oauth is the secret a subscription login is saved as: renewable by the
// control plane at the provider's token endpoint.
export function oauth(login: Vendor, provider: Provider): Login {
  if (
    typeof login.accessToken !== 'string' ||
    !login.accessToken ||
    typeof login.refreshToken !== 'string' ||
    !login.refreshToken
  ) {
    throw new Error('incomplete credential')
  }
  const client = provider.oauth as OAuth
  const out: Login = {
    token: login.accessToken,
    refreshToken: login.refreshToken,
    tokenUrl: client.tokenUrl,
    clientId: client.clientId,
  }
  if (typeof login.expiresAt === 'number') {
    out.accessTokenExpiresAt = login.expiresAt
  }
  // Copied verbatim, never defaulted: an absent scope list has to stay
  // absent so nothing downstream can mistake a guess for what the
  // authorization server actually granted.
  if (Array.isArray(login.scopes)) {
    const scopes = login.scopes.filter((s: unknown) => typeof s === 'string' && s)
    if (scopes.length) {
      out.scopes = scopes
    }
  }
  if (typeof login.subscriptionType === 'string' && login.subscriptionType) {
    out.subscriptionType = login.subscriptionType
  }
  return out
}

// credentialsFile is the delivered .claude/.credentials.json for a saved
// subscription login.
export function credentialsFile(
  login: Pick<Login, 'scopes' | 'subscriptionType'>,
  envName = 'CLAUDE_CODE_OAUTH_TOKEN',
): File {
  return {
    path: '.claude/.credentials.json',
    content: JSON.stringify(
      {
        claudeAiOauth: {
          // Only this credential leaf is bound to a sentinel.
          accessToken: { $secret: envName },
          refreshToken: 'discobox-refresh-happens-in-the-control-plane',
          expiresAt: 4102444800000,
          scopes: login.scopes,
          subscriptionType: login.subscriptionType,
        },
      },
      null,
      2,
    ),
  }
}

export default {
  credentials: {
    // The subscription login is .claude/.credentials.json's; the API key is
    // the second document's, .claude.json, which also holds onboarding and
    // trust.
    logins: (doc, path) =>
      path === LOCAL_STATE
        ? doc.primaryApiKey
          ? [
              {
                provider: 'anthropic-key',
                value: { key: doc.primaryApiKey },
                localId: 'primaryApiKey',
                raw: doc.primaryApiKey,
              },
            ]
          : []
        : doc.claudeAiOauth
          ? [
              {
                provider: 'anthropic',
                value: doc.claudeAiOauth,
                localId: 'claudeAiOauth',
                raw: doc.claudeAiOauth,
              },
            ]
          : [],
    token: (l) => l.value.key || l.value.accessToken,
    // A subscription login is always one the control plane renews.
    renewable: () => true,
    // Claude Code clears both tokens after signing out. There is no local
    // login to preserve, so let the file installer restore delivery.
    signedOut: (l, token) =>
      l.provider === 'anthropic' &&
      (token === '' || token == null) &&
      (l.value.refreshToken === '' || l.value.refreshToken == null),
    renew(l, _doc, envName) {
      if (l.provider !== 'anthropic') return undefined
      const value = oauth(l.value, l.prov)
      return {
        value: { ...value },
        entry: JSON.parse(credentialsFile(value, envName).content).claudeAiOauth,
      }
    },
    // An API key delivered into .claude.json only creates the file: the
    // onboarding and trust there are the box's own.
    deliver: (planned) =>
      planned.map((t) => ({
        path: t.source.path ?? '',
        ...(t.provider === 'anthropic-key' ? { createOnly: true } : {}),
        content:
          JSON.stringify(
            t.provider === 'anthropic'
              ? { claudeAiOauth: t.entry }
              : { primaryApiKey: t.entry, hasCompletedOnboarding: true },
            null,
            2,
          ) + '\n',
      })),
    compose: (logins, path) =>
      path === LOCAL_STATE
        ? { primaryApiKey: logins[0].raw, hasCompletedOnboarding: true }
        : { claudeAiOauth: logins[0].raw },
    replace(doc, path, _credential, delivered) {
      if (path === LOCAL_STATE) doc.primaryApiKey = delivered
      else doc.claudeAiOauth = delivered
      return doc
    },
  },

  sessions: {
    // Claude Code keeps a directory's conversations as projects/<name>/*.jsonl
    // in its config directory, where the name is the cwd with every character
    // outside [A-Za-z0-9] made "-", and a name over 200 characters is its first
    // 200, "-" and a hash, found by that prefix (Claude Code 2.1.331). A
    // conversation file is written with its first message, so none means the
    // launch prompt never reached Claude Code, and `--continue` would exit 1 on
    // "No conversation found to continue".
    has(ctx) {
      const projects = path.join(
        process.env.CLAUDE_CONFIG_DIR || path.join(process.env.HOME || '', '.claude'),
        'projects',
      )
      const name = ctx.cwd.replace(/[^a-zA-Z0-9]/g, '-')
      let dirs = [name]
      if (name.length > 200) {
        const prefix = name.slice(0, 200) + '-'
        try {
          dirs = fs.readdirSync(projects).filter((dir) => dir.startsWith(prefix))
        } catch {
          dirs = []
        }
      }
      return dirs.some((dir) => {
        try {
          return fs.readdirSync(path.join(projects, dir)).some((file) => file.endsWith('.jsonl'))
        } catch {
          return false
        }
      })
    },
  },

  localState: {
    // Trust and onboarding are sandbox-local state. Merge only owned fields;
    // user preferences and a newer local login remain untouched.
    prepare(ctx) {
      let state: Vendor = {}
      try {
        state = JSON.parse(ctx.read(LOCAL_STATE))
      } catch (e) {
        if ((e as NodeJS.ErrnoException).code !== 'ENOENT') throw e
      }
      if (!state || typeof state !== 'object' || Array.isArray(state))
        throw Error('invalid local state')
      // Install the API-key sentinel from the same current context the agent
      // publishes for credential import guards, preserving a newer local login.
      let context: Vendor = {}
      try {
        context = JSON.parse(ctx.read('.config/discobox/harness-sentinels.json'))
      } catch (e) {
        if ((e as NodeJS.ErrnoException).code !== 'ENOENT') throw e
      }
      const key = context.sentinels?.ANTHROPIC_API_KEY
      if (
        key &&
        (!state.primaryApiKey ||
          (context.knownSentinels?.ANTHROPIC_API_KEY || []).includes(state.primaryApiKey))
      )
        state.primaryApiKey = key
      // A bound OAuth token with no credential document has nowhere to be read
      // from: the variable is file-delivered, so never exported. Give it the file
      // a document would, carrying the scopes and plan its credential was
      // recorded with (ADR 26-12-03-730). Claude Code takes a file-read token for
      // inference only with scopes beside it; a setup token's are exactly
      // user:inference, the default when none were recorded. The file is written
      // when absent, when it holds a known old alias of the binding, or when it is
      // still the file launch preparation last wrote. A delivered document or a newer local
      // login is kept.
      const oauth = context.sentinels?.CLAUDE_CODE_OAUTH_TOKEN
      const credentials = '.claude/.credentials.json',
        written = '.config/discobox/claude-code-credentials.sha256'
      let rendered: string | undefined
      if (oauth) {
        let current, mine
        try {
          current = ctx.read(credentials)
        } catch (e) {
          if ((e as NodeJS.ErrnoException).code !== 'ENOENT') throw e
        }
        try {
          mine = ctx.read(written).trim()
        } catch (e) {
          if ((e as NodeJS.ErrnoException).code !== 'ENOENT') throw e
        }
        let replace = current === undefined || ctx.hash(current) === mine
        if (current !== undefined && !replace) {
          const login = JSON.parse(current)
          if (!login || typeof login !== 'object' || Array.isArray(login))
            throw Error('invalid local credentials')
          replace = (context.knownSentinels?.CLAUDE_CODE_OAUTH_TOKEN || []).includes(
            login.claudeAiOauth?.accessToken,
          )
        }
        if (replace) {
          const recorded = context.metadata?.CLAUDE_CODE_OAUTH_TOKEN || {}
          const content = ctx.json(
            ctx.resolveReferences(
              JSON.parse(
                credentialsFile({
                  scopes:
                    Array.isArray(recorded.scopes) && recorded.scopes.length
                      ? recorded.scopes
                      : ['user:inference'],
                  subscriptionType:
                    typeof recorded.subscriptionType === 'string' && recorded.subscriptionType
                      ? recorded.subscriptionType
                      : undefined,
                }).content,
              ),
              { CLAUDE_CODE_OAUTH_TOKEN: oauth },
            ),
          )
          if (content !== current) rendered = content
        }
      }
      state.hasCompletedOnboarding = true
      state.hasSeenAutoDefaultNudge = true
      state.projects ||= {}
      state.projects[ctx.cwd] = {
        ...state.projects[ctx.cwd],
        hasTrustDialogAccepted: true,
      }
      ctx.atomic(LOCAL_STATE, ctx.json(state))
      if (rendered !== undefined) {
        ctx.atomic(credentials, rendered)
        ctx.atomic(written, ctx.hash(rendered) + '\n')
      }
    },
  },
} satisfies Adapter
