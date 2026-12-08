// GitHub Copilot's vendor operations for the shared runtime (harness/runtime).
// See DESIGN.md beside this file.
//
// Copilot keeps its GitHub login in .copilot/config.json under authTokens,
// keyed by host and login. The saved login is delivered as an environment
// variable (COPILOT_GITHUB_TOKEN), never a file, so handoff retires the local
// token rather than replacing it, and nothing is delivered into the document.
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'

import type { Adapter, Login, Vendor } from '../runtime/types.ts'

export default {
  // Copilot keeps a session as session-state/<id>/ under COPILOT_HOME, and
  // writes its events.jsonl with the first message; a launch that sends none
  // leaves the directory without it. `--continue` resumes the newest session
  // that has one, whatever directory it ran in (Copilot 1.0.122).
  sessions: {
    has() {
      const root = path.join(
        process.env.COPILOT_HOME || path.join(os.homedir(), '.copilot'),
        'session-state',
      )
      try {
        return fs.readdirSync(root).some((id) => {
          try {
            return fs.statSync(path.join(root, id, 'events.jsonl')).isFile()
          } catch {
            return false
          }
        })
      } catch {
        return false
      }
    },
  },

  // The saved login is delivered in the environment, so handoff retires the
  // local token (credentials.store.retire) and no document is delivered.
  credentials: {
    logins(state: Vendor): Login[] {
      const user = state.lastLoggedInUser || {}
      if (typeof user.host !== 'string' || typeof user.login !== 'string') return []
      if (user.host.replace(/\/+$/, '') !== 'https://github.com') throw Error('unsupported host')
      const tokens = state.authTokens || {},
        key = `${user.host}:${user.login}`
      const localId = tokens[key] ? key : key + ':github',
        value = tokens[localId]
      if (!value || typeof value.token !== 'string' || !value.token) return []
      return [{ provider: 'github', value, raw: value, localId }]
    },
    token: (l) => l.value.token,
    deliver: () => [],
    replace(doc, _path, c, _delivered, current) {
      delete doc.authTokens[c.localId]
      const sibling = c.localId.endsWith(':github') ? c.localId.slice(0, -7) : c.localId + ':github'
      if (doc.authTokens[sibling]?.token === current.value.token) delete doc.authTokens[sibling]
      return doc
    },
  },
} satisfies Adapter
