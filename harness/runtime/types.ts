// The contract between the shared runtime (runtime.ts) and a built-in's
// vendor adapter (harness/<dir>/adapter.ts), and the parts of a declaration
// (harness.json, harness.Declaration in Go) the runtime reads.

// Vendor is a document in a vendor's own shape: a CLI's credentials file or
// native export, parsed from JSON. Its shape is the adapter's to know; the
// runtime reads only the fields it names in a login's value (Login.value, and
// OAuthLogin for the planning helpers).
// oxlint-disable-next-line typescript/no-explicit-any
export type Vendor = any

// A home-relative file the runtime exports or delivers.
export interface File {
  path: string
  content: string
  createOnly?: boolean
}

export interface OAuth {
  tokenUrl: string
  clientId: string
  encoding?: string
}

// A provider of the save-back definition (harnesscapture.Provider).
export interface Provider {
  id: string
  envName: string
  types: string[]
  host?: string
  oauth?: OAuth
  multipleAccounts?: boolean
  manualRoutes?: string
  routes?: unknown[]
  typeRoutes?: Record<string, unknown[]>
}

export interface SettingSpec {
  path: string
  format: 'json' | 'jsonc' | 'toml' | 'yaml'
  exclude?: string[]
  createOnly?: boolean
  fields?: Record<string, string>
}

// The save-back definition (harnesscapture.Definition).
export interface Definition {
  version: number
  watch: string[]
  providers: Provider[]
  settings: SettingSpec[]
  credentialFiles: string[]
  credentialSettings?: unknown[]
  exportCommand?: string[]
  handoffCommand?: string[]
}

// Where a harness's logins live, and what its documents are like
// (credentials.store). Every path in capture's credentialFiles is a credential
// document; document is the store's own and comes first, and any other is a
// file the CLI shares with other state of its own.
export interface Store {
  strategy: 'none' | 'file' | 'native'
  none?: string
  document: string
  database?: string
  importFailure?: string
  // The document holds one login at a time: one a save selects replaces it.
  single?: boolean
  // Handoff removes the local login rather than replacing it: the saved
  // login is delivered somewhere else (an environment variable), so the
  // document carries nothing of it.
  retire?: boolean
  // What an absent delivered document reads as, when not {}.
  empty?: string
}

// The parts of a declaration the runtime reads.
export interface Declaration {
  id: string
  name: string
  install: { none?: string; executable?: string }
  launch: { none?: string; resumeNeedsSession?: boolean; prompt?: { form: string } }
  environment: { fromSettings?: string }
  settings: { files?: File[]; policy?: { asset: string; path: string; layer: string }[] }
  localState: { trust: { strategy: 'none' | 'local-state' | 'system-layer'; layer?: string } }
  credentials: { store: Store }
  capture: Definition | { none: string }
}

// An OAuth login, as the planning helpers read it.
export interface OAuthLogin {
  type?: unknown
  access?: unknown
  refresh?: unknown
  expires?: unknown
  [field: string]: unknown
}

// One login in a credential document: its provider, its fields (value) and
// the entry exactly as the document holds it (raw), and what names it in that
// document (localId). path is the document's, which the runtime records.
export interface Login {
  provider: string
  // The runtime reads its key or access token (the default token), env,
  // enterpriseUrl and apiEndpoint (a login it cannot save), and accountId,
  // metadata.accountID or email (its account).
  value: Vendor
  localId: string
  raw: Vendor
  active?: boolean
  path?: string
}

// A login as a document stores it, which is all reconsideration needs.
export type Stored = Pick<Login, 'provider' | 'raw'>

// A login the export accepted, with the provider and the token it spends.
export interface Accepted extends Login {
  prov: Provider
  token: string
  knownName?: string
}

// A login's secret: the credential saved, and the entry delivered for it.
export interface PlanItem {
  provider: string
  envName: string
  type: string
  kept: boolean
  value?: { token?: unknown } & Record<string, unknown>
  entry?: Vendor
  host?: string
  notice?: string
}

export interface Planned extends PlanItem {
  source: Accepted
}

// A credential an export or a candidate carries.
export interface Credential {
  provider: string
  envName: string
  type: string
  localId: string
  generation: string
  account: string
  keep: boolean
  // The saved secret, in its provider's shape.
  value?: Vendor
}

export interface Sentinels {
  [envName: string]: string
}

// The input an export, a reconsideration or a handoff is given.
export interface Input {
  version?: number
  baselineOnly?: boolean
  baseline?: { files?: File[] }
  sentinels?: Sentinels
  knownSentinels?: Record<string, string[]>
  files?: File[]
  credentials?: Credential[]
  candidateId?: string
  reconsider?: Reconsider
}

export interface Reconsider {
  candidate: {
    id?: string
    credentials: Credential[]
    baseline?: { files?: File[] }
    files?: { path: string; remove?: boolean; file?: File }[]
  }
  replaceCredentials: string[]
  current: { files?: File[] }
}

export interface Diagnostic {
  path: string
  code: string
  message: string
}

export interface Export {
  version: number
  files: File[]
  credentials: Credential[]
  diagnostics: Diagnostic[]
  protectedPaths: string[]
}

export type HandoffState = 'applied' | 'local-conflict' | 'retryable-failure'

export interface CommandOptions {
  // Milliseconds; 0 is none.
  timeout?: number
}

// What the runtime hands an adapter: bounded helpers, never the sandbox's
// configuration.
export interface Helpers {
  REFRESH: string
  FAR_FUTURE: number
  hash(value: unknown): string
  json(value: unknown): string
  reference(name: string): { $secret: string }
  read(path: string): string
  atomic(path: string, content: string, durable?: boolean): void
  safePath(path: string): string
  command(bin: string, args: string[], input: string, options?: CommandOptions): string
  resolveReferences(value: unknown, sentinels: Sentinels): Vendor
  cleanValue(value: Vendor): Record<string, unknown>
  parse(text: string, format: SettingSpec['format']): Vendor
}

// Renewing an OAuth login from the control plane: the provider's public
// client (harnesscapture.Provider's oauth).
export interface Renewal {
  tokenUrl: string
  clientId: string
  tokenRequestEncoding?: string
}

// What a provider store's planner is handed: the shared planning machinery
// (ADR 26-11-06-596 §3), and the previous save's delivered entries and
// secrets, by the secret name each entry's reference names.
export interface PlanContext extends Helpers {
  sentinels: Sentinels
  definition: Definition
  // The entries the previous save delivered, by the secret each names, and
  // what each secret was.
  previousEntries: ReadonlyMap<string, Vendor>
  previousSecret(envName: string): { type?: string; host?: string } | undefined
  // A secret's name for a provider: <PREFIX>_<PROVIDER>_CREDENTIAL.
  secretName(prefix: string, provider: string): string
  // How the control plane renews a provider's OAuth logins, if it can.
  renewal(provider: string): Renewal | undefined
  // The renewable secret for an OAuth login, which the control plane
  // refreshes with its refresh token.
  renewableSecret(renewal: Renewal, login: OAuthLogin): NonNullable<PlanItem['value']>
  // What a login that nothing renews says: when it stops working, or that it
  // already has. undefined when it does not expire.
  notice(provider: string, login: OAuthLogin | undefined, again?: string): string | undefined
}

export interface PrepareContext extends Helpers {
  // The working directory the launch prepares, as the kernel names it.
  cwd: string
  store: Store
}

export interface TrustContext extends Helpers {
  // The layer as it is, or undefined when it does not exist yet.
  previous: string | undefined
  baseline: string
  // The real path of the folder to trust.
  cwd: string
}

export interface Plan {
  plan: PlanItem[]
  skipped: string[]
}

// A built-in's vendor operations, by capability (ADR 26-11-06-596 §3). A
// capability is present exactly when the declaration selects it (required in
// runtime.ts says which), and its own methods are required; the few optional
// ones are refinements with a stated default. settings is the one capability
// a harness adds without a declaration selecting it: it refines how its
// settings files are captured, and by default they are captured as written.
export interface Adapter {
  // A capture definition: the logins the CLI writes, and how they are saved,
  // delivered and handed off.
  credentials?: Credentials
  // credentials.store.strategy native: the CLI's own store.
  native?: NativeStore
  // localState.trust.strategy local-state: trust and onboarding the CLI keeps
  // in its own files.
  localState?: LocalState
  // localState.trust.strategy system-layer: the CLI's system layer, trusting
  // a folder.
  systemTrust?: SystemTrust
  // launch.resumeNeedsSession: whether there is a session to resume.
  sessions?: Sessions
  // environment.fromSettings: environment derived from Discobox's settings
  // file at every launch.
  environment?: Environment
  prompt?: Prompt
  // A settings file the CLI writes its own bookkeeping into.
  settings?: Settings
}

export interface Credentials {
  // The logins in one credential document: as the CLI wrote it, as a save
  // delivered it, or as reconsideration composes it.
  logins(doc: Vendor, path: string): Login[]
  // The credential documents delivering the logins a save planned, each
  // written into the document its login came from (planned.source.path).
  deliver(planned: Planned[]): File[]
  // A document holding exactly these logins, for reconsideration. Required
  // unless the store retires logins, which leaves nothing to reconsider.
  compose?(logins: Stored[], path: string): Vendor
  // Handoff: the document with the saved login replaced by the one the save
  // delivers (delivered), or with it removed when the store retires logins
  // (delivered is then undefined); the runtime writes it. Required for a file
  // store. For a native store it writes the delivered login into the store
  // through the CLI and returns the export as it was, which nothing writes;
  // a store whose replacement takes several steps of its own, journaled,
  // implements native.handoff instead.
  replace?(
    doc: Vendor,
    path: string,
    credential: Credential,
    delivered: Vendor | undefined,
    current: Login,
    ctx: Helpers,
  ): Vendor

  // How a login becomes a secret. By default each provider's login is one
  // secret, its token, delivered as a reference. renew makes a login the
  // control plane renews; plan decides every secret of a store holding many
  // providers' logins, and is given each login's value cleaned to what
  // delivery carries, with every alias of a known sentinel made current.
  renew?(
    login: Accepted,
    doc: Vendor,
    envName: string,
  ): { value: PlanItem['value']; entry: Vendor } | undefined
  plan?(logins: Accepted[], ctx: PlanContext): Plan

  // Reading a login. token: what it spends (by default its key or access
  // token). renewable: whether the control plane renews it as the CLI wrote
  // it (by default when it holds the delivered placeholders). signedOut: a
  // login the CLI cleared, which is not saved. unsupported: a login that
  // cannot be saved, which is protected.
  token?(login: Login): unknown
  renewable?(login: Login): boolean
  signedOut?(login: Login, token: unknown): boolean
  unsupported?(login: Login): boolean
}

export interface NativeStore {
  // The store as the CLI's own export reads it: what logins() reads.
  export(ctx: Helpers): Vendor
  // Import the delivered document before launch (guarded by the runtime).
  import(ctx: PrepareContext): void
  // Whether there is anything to import; by default always.
  importWanted?(ctx: PrepareContext): boolean
  // Hand a login off inside the store, journaled, instead of
  // credentials.replace on the export.
  handoff?(
    input: Input,
    credential: Credential,
    delivered: Vendor,
    doc: Vendor,
    ctx: Helpers,
  ): HandoffState
}

export interface LocalState {
  // Trust ctx.cwd and finish onboarding, in the CLI's own files.
  prepare(ctx: PrepareContext): void
}

export interface SystemTrust {
  // The system layer trusting ctx.cwd beside every folder it already trusts.
  layer(ctx: TrustContext): string
}

export interface Sessions {
  // Whether the CLI has a session for ctx.cwd to resume.
  has(ctx: PrepareContext): boolean
}

export interface Prompt {
  prepare(prompt: string): Record<string, string>
}

export interface Environment {
  // The variables Discobox's settings file (fromSettings) sets for the CLI;
  // settings is undefined when the file is absent or does not parse.
  fromSettings(settings: Vendor): Record<string, string>
}

export interface Settings {
  // A settings file without the CLI's own bookkeeping, which is not the
  // user's intent.
  normalize(path: string, body: string): string
}
