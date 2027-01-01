# tui — review rules

## The mouse and the hit map

- **A control you draw must mark itself** (`zones.mark`, the `markRow` /
  `markList` helpers, and `viewHints` for a key line). The window has no widget tree, so a control that is
  drawn but not marked is simply unreachable by the pointer — and the failure
  is silent: nothing logs, nothing looks wrong, the click just does nothing.
  Adding a row, a band, or an offer to a key line means adding its mark in the
  same place it is drawn.

- **Never compute a position twice.** Mark from the numbers the draw used, at
  the origin the composing code pushed (`zones.push`/`pop`), never from a
  second pass over the layout arithmetic. A hit map recomputed from the layout
  drifts from the frame the way a column header budgeted apart from its rows
  drifts out of line when a column drops — which is why `tailColumns` budgets
  both from one arithmetic — and there are no pixels to show it.

- **A hint that names a key carries the key.** `hints()` returns `hint` pairs,
  not formatted text. A new offer written as `says("x archive")` looks right on
  screen and is dead to the pointer; use `keyed`/`pressing`.

- **Shade from the same numbers you mark with.** `zones.hovering` takes the
  rectangle the mark took, at the same origin, in the same walk. A hint drawn
  as live somewhere other than where it is pressed is a button that lies about
  itself.

- **A link is a control, not just an escape sequence.** An OSC 8 link in the
  chrome answers Ctrl-click through the terminal; a plain click reaches the
  window instead, so the span it occupies is marked (`urlHit`) and lit from the
  same walk that draws it (`paneHeaderFields.render`). Adding a link to a
  header field means adding it as a `headerSpan` with its URL, not as more
  text in an existing span — an unmarked one is a link that silently does
  nothing when it is clicked the way links are clicked.

- **A control that answers a press outright must take the gesture**, so it does
  not also start a drag-select of its own label (`press` returns whether it did).
  One that only points at something — a row — must not, or the row's text stops
  being selectable.

- **A control that loses its action stops being a control everywhere it is
  reached**: its press stops taking the gesture, its palette command turns off
  with a reason, and a key bound to it says why it did nothing. Taking only the
  label away leaves a band that swallows clicks and blocks selecting its own
  text, and a command offered as enabled that does nothing
  (`bannerSpan.inert`, the refused harness login).

## Selection

- **Everything on screen is inside the frame `paintChrome` is handed.** The
  chrome selection addresses the grid parsed from that frame, and the
  selection's `snap` (`github.com/discobox-ai/x/selection`) *clamps* a press
  past the last line instead of dropping it.
  So a row appended to the view after the paint is not inert: it silently hands
  its presses to the row above it, and the only symptom is a drag that
  highlights the wrong line. Anything that wants to sit outside the window —
  under the border, beside it — goes on an existing row instead.

- **One selection on screen at a time.** A press that starts one clears the
  others (`clearSelections`, `clearPaneSelections`); two highlights racing to
  answer the next copy is the bug this prevents.

- **A selection whose text no longer reads back identically is cleared**, never
  left highlighting whatever the recompose moved under it (`paintChrome`).

## Layout

- **The composer's height is a function of its contents**, so `layout()` runs
  after every key *and* every mouse event — a press that changes what is in the
  field changes where everything under it is drawn.
- **Segment text by `ansi.FirstGraphemeCluster`, not by the decoder alone,
  when it is the cluster that matters** (`forWidthMethod`).
  `DecodeSequenceInString` reads an ASCII character on its own, so a keycap
  (`1️⃣`) comes back as `1` and a cluster of no width, and a width check over
  those pieces passes on a cluster the emulator gave two cells. The first
  version of the WcWidth rewrite missed keycaps this way: the line measured
  right and everything after the keycap sat a column left.

## Key routing

- **What draws in front takes the keys.** `View`'s precedence is the contract:
  a modal (`modalUp` — a dialog, the run options), then a
  pane (`inPanes`), then the harnesses/secrets/pools pages, then the console.
  `updateKey`, `updatePaste` and `hints()` must follow the same order.
  The harnesses, secrets and pools pages are the trap: they stay open behind
  a workspace drawn over them, so a check on
  `harnessesOpen`/`secretsOpen`/`poolsOpen` that is not guarded by
  `!m.inPanes()` steals every key from the terminal drawn over it — and on
  those pages the stolen keys are commands.
  The list in the workspace tree is the same trap from the other side: while
  it has the keys beside a page (`listHasKeys`), the page's keys, hints and
  paste are not the page's, and every one of the three asks it — a page
  whose key line kept offering its own keys offered Enter as "bind" while
  Enter attached the box under the list's cursor.
  The audit screen is the trap a third way: it is drawn over the panes, so
  anything that reaches a page from it — the leader's F3, say, to the
  harnesses page — closes it first (`openPage`), or the audit comes back in
  front, takes its keys into the audit search, and leaves nothing to click.

- **A dialog opened by a slow read waits behind a card of its own, and
  replaces only that card.** The answer arrives whenever the server gives it;
  opened unconditionally, it lands over whatever the person has moved to —
  a workspace, another dialog — and takes its keys, and clearing `m.busy` on
  the way ends somebody else's line. Put a `statusDialog` up, carry it in the
  answer, and open the result only while `m.dialog` is still it
  (`askSettings`, the pool cards). The harness config card
  (`harnessCardMsg`) predates this rule and does not wait behind a status
  card. Do not copy it. New cards have twice been copied from it and from the
  harness-changes review card, which has since been removed.
  A status card is not the window's wait unless it is marked `windowWait`:
  the create's narration writes into, and its end takes down, only that one.
  Testing `kind == dlgStatus` instead let a create's progress overwrite the
  settings card and close it under its read.

- **A paste is not the person's say-so to send local files.** Anything a
  box runs can set the clipboard (OSC 52 is forwarded, `copyText`), and the
  person pastes it later without looking. A paste that would copy files off
  this machine — the files panel's drop — shows what it would send and waits
  for Enter (`filesDrop`); acting on the paste itself let a planted list of
  paths (`~/.ssh/id_ed25519`) be uploaded into the box. A confirmation lives
  only while the keys stay where it was asked: ended after every message
  once they leave (`syncFilesDrop`, deferred in `Update` so no early return
  skips it), not on each way out — the
  first cut cleared it on the panel's own keys alone, and a click elsewhere,
  a leader key or a switch of box left its "enter copy" live, and then a
  call placed after `update` missed the tree's early return for a click.

- **Input held behind slow work never holds the leader.** An image paste holds
  a pane's keys while it reads the clipboard and copies into the discobox,
  which can take minutes over a slow link; the leader and the key after it are
  the window's own commands — quit, detach, move — and holding them too left
  no way out until the copy ended.

## The screen

- **Anything the window re-reads on a beat goes through a `poll`.** One at a
  time, each request on a deadline of its own: a request sent every tick
  whether or not the last had answered is how a window open for hours ends up
  holding hundreds of them. It happened twice — the listing (the `poll` type's
  own comment), then the workspace's exec and service listings, which a hung
  transport grew to some 400 requests in flight (#1275). The rule has no
  exceptions. The harnesses page's beat reload (`loadHarnesses` from the
  `tickMsg` case) still breaks it, and the Pools page's first draft copied
  it. Don't copy it again: a page that re-reads on the beat copies the Pools
  page's `loadPools` (`poolPoll`, `poolsTimeout`), and sends it from `reread`,
  not from the `tickMsg` case: Ctrl-L is `reread` too, and a read left out of it
  answers "is this current?" with the old rows.
- **A poll whose rows belong to one server is abandoned when that server
  changes.** Queued behind the old server's read, the new server's rows wait
  for a server that may have stopped answering. The Pools page made a healthy
  server wait up to 15 seconds this way. Cancel the old request, send the new
  one, and check the answer's number (`abandonPoolsRead`), or the old answer
  ends the new read.
- **Nothing but `syncConfigServer` reacts to a change of the header's
  server.** `Update` runs it after every message. The palette and the saved
  view once moved `list.server` without it, so the config pages kept one
  server's rows under another's name, and an action sent one server's ID to
  the other. Never make a caller of a server change responsible for the
  reload. The run options' lists follow their own Server row
  (`optionsServer`), not the header.
- **A card that promises something is saved whatever the answer needs a
  request of its own for it.** The server applies an update whole or not at
  all. The resize card said a rename was saved either way, and a refused size
  took the rename with it.

- **Bubble Tea's own messages arrive in no order.** The size it opened with,
  the color profile, the environment and every answer to `RequestWindowSize`
  are each sent from a goroutine of their own, so one asked for later is not
  newer. Never treat the last one to arrive as current because of when it was
  asked for. The window's size is re-read on every change instead
  (`WindowSizeMsg` in `update`): the opening size arriving after the
  window's own re-read left it drawing for 40 rows on a 38-row terminal
  (#182).

- **A frame the window holds only briefly is a frame that may never be drawn.**
  The renderer keeps the latest frame and writes whichever is current when its
  own clock fires, so anything a frame is meant to *do* cannot be timed out
  with a pause of ours.

- **What the window sets on its terminal that Bubble Tea does not reset, it
  takes back twice**: on its own way out, once the program has ended
  (`Run` → `clearProgramStatus`), and in `termguard`'s reset for a window that
  died. `termguard` writes only after a crash, so a reset kept there alone is
  missing from every ordinary quit — the OSC 7501 record the window speaks
  for its box would stay on the user's tab, claiming the box is working long
  after the window that knew is gone.

- **Every DA1 the window asks is counted in `attributesOwed`, and every DA1
  answer settles one** (`Update` → `isProbeSettled`), whichever asked it. The
  program-status probe asks one at startup and takes the first answer as its
  own; the way out (`beginExit`, then `settleExit`) asks the rest, only once
  the window is closed (`m.quit`), where no answer reaches the probe. A DA1
  asked anywhere else would settle the probe early, or be swallowed by it:
  anything else that needs DA1 shares the probe's. A DA1 written without counting it ends
  the window before its answer is read, leaking it to the shell (#1506).

- **Every console `Model` frame is on the alternate screen.** Nothing is printed inline: rows
  left on the primary screen surface again on the way out or around a
  `tea.Exec`, and nothing here erases them. `View` stamps `AltScreen`; a
  builder does not.
  The standalone `ComposePrompt` is deliberately inline: it owns and clears
  its rows, starts at two editable lines, and grows without hiding shell history.
  Wrap its footer explicitly and budget those rows when sizing the editor,
  so narrow terminals show both the submit and discard-confirmation keys.

- **A window that is one command's own (`Model.oneShot`) never lands on the
  list.** Anything new that leaves the workspace decides where it starts what
  that window does instead — `Model.exit`, or a wait screen until it can
  (`archiveWorkspace`) — rather than inferring it later from screen state. An
  archive from the workspace once fell through to the launcher's list, and a
  first fix inferred the exit in `verbDone` from `attach != nil` and no panes,
  which also fired on unrelated verbs and showed the list while it waited.
  A run's failures before its workspace — the create itself, the harness
  questions and setup — once only reported on the status line, which in such
  a window is the list; they go through `Model.runFailed`. Leaving the setup a
  run stopped for, and answering a question put up over the wait, were missed
  the same way. This is the third time: check every path a new modal or
  pane closes by — key, click, detach, failure — for what it uncovers.
  The sign-in question missed it again: a program that is handed the terminal
  (`Model.exec`) redraws the window before its result arrives, so the wait
  screen goes up before the handover (`dialog.back`), not after it.
  Ctrl-C skips a card's `onCancel`. A card asked before the create goes
  through `leavesTheRun`, which makes Ctrl-C there fail the command as Esc
  does.
  A box link pressed in a bare attach was the fourth: `landOn` would have
  parked the attached box and opened another, while `m.attach` and `made()`
  went on naming the first. A path reachable inside such a window that
  would switch to a *different* box decides what the window does instead
  (`focusAddressed` says how to open it); opening the window's own box, as
  a run does with the box it made, is what the window is for.

- **Text the window builds from a pane's output is box-written.** A link
  in a pane, and everything parsed out of one, was printed by the program
  in the box, and the status line is drawn outside every pane's emulator.
  Such a value goes into a message with `%q`, or through `termsafe.Escape`
  (cli/REVIEW.md), never raw with `%s` or `+` (`say` in `boxlinks.go`). Parsing makes it worse,
  not better: `ParseSandboxAddress` percent-decodes the path, so a link that
  is plain printable text turns into an ID carrying a real ESC.

- **A form that opens on escaped text never saves the escapes for a field
  left alone.** It leaves the field out of the update, or sends the stored
  value carried beside the shown one (`SecretOAuth.Stored`). Why: the secret
  card saved a stored client ID's U+200B as the text `\u200b` when only the
  tokens were replaced.

- **A service's text arrives terminal-safe; keep it that way where it is
  mapped.** Its name, description, status, problem, error and file name, a
  service exec's name, and a port's service name are escaped by
  `internal/cli` as it builds this package's types (`tuiService`, `tuiExec`,
  `sandboxListeningPorts`), never at the places they are drawn, and a
  service with no name is named by its ID escaped there too. The box wrote
  every one of them, and this package draws them outside every pane's
  emulator, where a control sequence acts on the user's terminal. One field
  reaches many places — a service's name is the tab, a pane's title edge,
  the services menu and the status line — so escaping where it is drawn
  misses one: escaping it in the menu missed the tab (#913). A new field of
  box-written text is escaped in the mapping that builds it; an ID the
  console sends back stays raw, and is never what it shows.
- **A tool catalog's text is box-written too.** A tool's name, description
  and problem come from a repository's declarations or the box's own catalog
  listing, and the name is a pane's title and tab, the picker's row and the
  status line; `tuiTools` escapes them as it maps the catalog, the way
  `tuiService` does a service's. They went unescaped until a picked-up tool
  pane started taking its label from the catalog (#1782).

- **A secret's refresh command and format are escaped where they are drawn.**
  They cannot be escaped in the mapping as its OAuth fields are
  (`SecretOAuth.Stored`): the console runs the stored command, and the edit
  card compares with it. Draw a command with `refreshcmd.Display` and a format
  with `termsafe.EscapeHidden`. An edit row can show no escape, so it opens
  without hidden characters (`withoutHidden`), and the card says above the form
  what command and format are stored. Why: a person approves the command by
  reading it, and the renderer dropped the text an erase-line sequence
  covered (#2663).
- **An edit card compares a text row with the text it opened with.** A
  row leaves out hidden characters, so comparing with the stored value sees a
  change nobody made and sends the altered text (`editSecretForm`, #2663).
  Where the two differ, the card asks whether to save the row as it reads
  (`cleanRow`), since retyping that text is no difference either.

## The workspace tree

- **A workspace's state is a field of `workspace`, never loose on `Model`.**
  Parking moves the whole value aside and unparking moves it back, so a field
  added beside it on `Model` is one that silently belongs to whichever box is
  on screen after a switch. What is the screen's alone — the generation, the
  opens in flight, the audit — is ended in `endLiveScreen`, the one teardown
  closing and parking share.
- **What the attach holds is never torn down in `parkWorkspace`.** The push
  loop (`pushGen`) and the port forward belong to the attach, not the screen:
  a parked box still pushes, and its local ports still answer. The forward
  ends only in `closeStreams` (detach, quit, the box's session ending); the
  push loop ends when its workspace leaves the window (`pushLoop` finds it
  neither on screen nor in `m.parked`). A wait on one
  of them is keyed by what it waits on, not by `wsGen`, or the park's new
  generation drops its next wake — `forwardChanged` re-arms a parked
  forward's wait. Parking once closed the forward, and a page open on a
  forwarded port stopped answering while another box was on screen.
- **The busy line is the screen's to end only when the screen owns it.** A
  create's narration is the window's: it keeps reporting into the workspace
  the create goes to (`watchCreate`), so `endLiveScreen` leaves it running
  (`createNarrating`). Never save and restore `busyGen` around a park to keep
  a narration alive — the generation only goes up, and a restored one
  revives whatever owned the line at the save.
- **Two messages from one `tea.Batch` arrive in either order.** Each runs on a
  goroutine of its own, so a create's "server took it" (`promptSpentMsg`) can
  land after its "done" (`createdMsg`). What one learns of the other goes in a
  record both carry (`createWatch`), not in a window-wide field, which a
  second create started in between overwrites too.
- Install an operation's progress status before launching its asynchronous
  work. Batching the start notice with the operation lets a fast completion
  arrive first; a late "merging…" once erased GitHub's merge refusal, and a
  late "copying…" an image paste's "disk full" (a Windows CI flake). Put it
  up with `m.update(status(…)())` and batch what that returns (its expiry): a
  handler already runs inside `Update`, which does its after-message work
  once, around the whole message.
- Never batch a one-time notice (an error, which does not time out) beside an
  operation that reports its own outcome. Whichever lands last stays, so the
  notice can replace the failure for good; and installing it first does not
  help, since the operation's progress replaces it at once, unread. Say it only
  on a path with nothing else to report, or in the operation's own report
  (`imagesRead`'s clipboard watch notice).
- **Anything a pane started that answers it later finds it with `heldPane`.**
  A parked workspace's panes are still attached and still running; an issue
  read, a files changed session or an image paste that looks its pane up on
  screen only drops the answer for good once the box is switched away from —
  an issue tab froze that way. What `updateParkedPane` refuses a parked pane
  is refused on every `heldPane` path as well: a clipboard write (OSC 52)
  from a box that is not on screen is dropped, or a box switched away from
  replaces what the user just copied from the one they are in.
- **A walk that ends anywhere but the panes leaves no leader armed.** A run
  of the leader's Ctrl-↑↓ re-arms the leader in the pane it lands in; a walk
  that stopped on a row gave the list the keys, and a leader re-armed in the
  pane left behind took the next Ctrl-K or Ctrl-J typed there as another
  walk. Re-arm only while `inPanes()`.
- **A bare attach's chrome is the only thing a box cannot draw.** The box's
  terminal has every row but the status line, so a dialog the window puts up
  is told from one the box draws by covering that line too: every dialog,
  card and band stands in place of the whole window, and the window returns
  to its chrome for the credential band. Nothing may be drawn over the box's
  rows as though it were the window's own, and nothing may leave the status
  line standing under a prompt for a secret.

## The list

- **A row a summary listing served has no ports, program text or
  provisioning text** (`Sandbox.Summary`, ADR 26-12-07-683). Code that reads
  `Ports`, `Agent.Msg`/`Title` or `Provisioning` of a box that need not be
  the focus — a marked row, a dialog's target — reads it empty and falls
  back silently. Read the box's detail first (`DataSource.Detail`), or say
  why the fallback is right. The name, given name and activity are the
  server's own fields and are on every row.

- **A row's key and the window's key differ in a one-server window.** The
  list indexes rows by their own `Server`, which is `""` there
  (`sandboxList.index`, `setDetail`), while `boxByRef` and `m.boxRef` name it
  by the primary (`Session.serverName`). Look a row up through `m.boxRef`; a
  raw `boxRef{s.Server, s.ID}` handed to `boxByRef` misses and returns a
  blank box, silently. The focus's detail read did that, and its tests passed
  only because the fake session named no primary: give a test's session a
  `PrimaryServer`.

- **A change to the list's rows reads the cursor's box before it changes
  anything** (`sandboxList.keepingCursor`). The cursor is a row number, kept
  on its box by finding the box again after the change; a change made in
  place first — rows of `l.all` given a new state, as an archive's marks do —
  makes the box that was under the cursor one that is already gone, and the
  cursor lands on whichever box slid into its row. The first cut of the
  archive marks did that, and broke the tree's move to the next box after an
  archive.

## Saved state

- **The window's memory is one per machine, shared by every window open at
  once** (`Session.Draft`, `View`, `LastSource`; ADR 26-10-20-596). "Nothing
  changed since this window last wrote it" is not "the store still holds it":
  another window may have written since. Anything that skips a write on that
  basis must still write what must survive on the way out (`saveDraftNow`).

## The run options

- **A row for a comma-separated flag splits the value it is typed** (`option.commas`).
  The preview writes the row's entries as flags, which a StringSlice flag splits
  on commas; a row that keeps `a,b` as one entry sends what the preview would
  not, and the server refuses it only after Enter. The egress rows shipped that
  way first.
- **A new row is a line on every terminal.** Drive the run options panel and
  the unfolded create card at 80x24 before adding one, with the Pool and
  Server rows shown too. Neither scrolls its settings rows: the card drops its
  command preview first and then loses its key line, and the panel, which has
  no height budget at all, loses its bottom (#2036).

## Tests

- **A command that waits by design goes through `listen`; a timer through
  `tick`.** Never `tea.Tick`, and never a bare read of a channel, a select or
  a follow in a returned command: a test runs every other command to its end
  and fails, naming it, on one that does not finish (`TestABlockingCommandIsNamed`).
  Nothing that does finite work is wrapped, or a test never sees it work.
- **A driver test waits for what it asserts.** A fake records a call from the
  command's goroutine, before the window has the answer: wait on the window's
  state, not on the fake's.
- **An attach test that needs other boxes waits for `m.list.loaded`.**
  The primary terminal can open before the first listing, since attach starts
  from its given box. Waiting for terminal output alone left the box-link test
  clicking before it could identify the other box and reporting it missing.
- **A driver test runs in `synctest.Test`.** Build the model, its fakes and
  their channels inside the bubble: one made outside it is not the bubble's,
  and a goroutine blocked on it holds the clock still. Inside, `time` is the
  test's clock, which moves only when the window is idle, so a wait, a settle
  or a sleep is exact on any machine. A goroutine a test leaves running fails
  it when the bubble ends; close what was opened rather than leaving it.

## The files changed

- **A files changed session ends on every way out.** The listing never shows
  one (`Exec.FilesChanged`), so whatever lets go of its window without
  ending it — closing a tab, replacing it, detaching, quitting the console —
  leaves it running where nothing will find it. Ends go through
  `reviewWindow.end`, counted in `reviewEnds`, and `Run` waits for them
  (`EndReviews`): an end started from a goroutine on the way out is lost when
  the process exits first — `TestQuittingTheConsoleEndsTheFilesChanged`.
- **A files changed window is let go only through `closeReview`.** It ends
  the session and closes the window's pane; a bare `v.review = nil` leaves
  the pane's input goroutines running for as long as the console does.
- **A files changed window with no session to send to has its own keys.**
  While it starts, and once it ended on its own, every key would go to a
  terminal with no stream and be dropped, the way back included; `reviewKey`
  takes `q` and Esc then — `TestFilesChangedThatDoNotStartAreGivenUpOn`.


- Credential consent and Git prompting belong to the active operation's
  narration feed. Serialize them across concurrently delivered sources; a
  stale feed or dismissed question must release the worker with a decline.
  Return terminal ownership through `tea.ExecProcess`, and keep Git credential
  stdout captured by the delivery layer, never rendered.
- Never pair the listing's name (`Sandbox.Name`) with a program's `msg`: it
  can hold that msg (`sandboxmeta.Title`, ADR 26-10-31-618), so a record or
  line that shows both says it twice, once from a poll that lags the stream.
  Name a box without its program's words where the msg goes beside it
  (`recordTitle`).
- **What a request's consent cards say a binding becomes follows the
  server's rule, fate by fate.** The routes a replaced binding gains are shown on whichever
  binding `bindingplan` keeps (`plan.Keep`: an `Updated` one, or the
  delegation of a `Split`), never on one fate alone, and "the same routes" is
  said only when the two lists are equal. A summary narrower than the rule
  tells the approver a widening is nothing — a first draft of `routeDiff`
  hid a split delegation's new routes that way.
- **A use part granted to replace is said by the whole `bindingplan.Use`
  plan, every variable included** (`replaces` through `replacedFields`):
  the server replaces the box's use of the secret wherever it is delivered.
  The grants held in the asked variable say only what the plan cannot — other
  secrets' additions, a harness config's or project's grant set aside — and a
  shortened lifetime is said of `plan.Keep`, the binding that takes the
  approval, never of a held grant that only loses its use. A card built from
  the asked variable's grants alone hid a binding in another variable that
  approving deleted, the second time a card said less than the server's rule.

## The leader

- **The window's own leader matching is a second copy of termpane's prefix
  rules, and must stay the same rules** (`updateKey`'s `leaderArmed` branch
  against `termpane.afterPrefix` and `handleKey`). Forgive the leader's own
  modifier on the second key and no other — no hand-written `ctrl+` forms,
  which under an Alt leader make Ctrl-L mean one thing on the list and another
  in a pane — and match the leader itself in full before forgiving anything,
  or the leader twice runs its bare letter's command (Ctrl-Q Ctrl-Q quitting).
  Both slipped in once, when the leader grew an Alt form.
- **A key the window takes ahead of termpane must yield to the leader**
  (`imageInput`'s image keys, and anything like them). `NormalizeLeader`
  accepts any Ctrl or Alt letter, so a key taken first is one some user's
  leader is, and a leader that cannot be pressed in a harness terminal leaves
  no way out of it.

## Harnesses

- **The refused harness login's band never sends a person to sign in on the
  box it shows on.** A box can provoke it: a status its harness declares
  refuses the login (Claude Code's `403`) is one the agent can draw for a
  model or a policy it may not use (ADR 26-12-01-379). Whatever the band, its
  press, or its command says, it points to a sign-in from a client
  (`signInElsewhere`). A login typed into the box that showed the band is
  readable by the code in that box.
- **Nothing offers to set a harness up.** Every harness runs (ADR
  26-11-02-152). A new action, card, or band must not send somebody to
  configure a harness outside a box, because that setup step was removed.
  Signing in is a login, not setup, and two places offer it: the login picker
  (`l`), and the question a launch asks when its harness is signed out
  (`launch_signin.go`, ADR 26-12-22-640). The question always has Launch
  anyway, because a harness does not need a login to run. A server that can't
  say whether the harness is signed in must not hold the launch up.
- **Nothing offers to save what a box changed.** A login made in a box is
  never saved (ADR 26-12-18-506), and a delivered login is put back over it
  (ADR 26-12-23-117). A card, band, or help line must not say
  that a box's settings or login can be reviewed, saved, or shared, because
  that feature is gone. To share a login with other boxes, a person signs in
  from here or binds a secret.
- **A band's leader key is bound in two places**: the pane's prefix bindings
  (`pane.go`) and `updateKey`'s over-the-audit switch, since the audit screen
  covers the panes but still draws the band. A band key was once added to the
  pane's prefix bindings and not to the audit switch, and over the audit
  screen the key typed into the search.
- **Moving a command into `actions()` moves its dispatch too.** An action's
  leader key arrives as `paneActionMsg`, which a tool's screen holds back
  (`underScreen`), not as `consoleCommandMsg`, which it does not; and the
  list reaches it through `act`, on the selection. When the request answer
  became an action, its band's leader key went dead over a tool, and its
  old `updateList` case kept answering the cursor's row while the key line
  and the menu, on the selection, refused it. Delete the special case, and
  check every band that names the key.
- **A key line's order is its priority.** It is cut whole offers from the
  tail (`fitHints`), so where an offer sits decides at which widths it exists.
  `! next request` sat behind every action and never showed at 140 columns;
  moved ahead of them, it pushed `C answer request` off at about 100. Moving
  an offer forward is checked against what it pushes out, on a rendered
  frame at the width where they compete.
- **Measure a new header offer at 80 columns.** The header's row is cut to
  fit by `fitHeaderHints`, which keeps help and quit and drops the pages from
  the end. Before it was, one more offer (`F5`) took the whole row off an 80
  column window, help and quit included, and no test failed.
- **Nothing unprompted that answers to single letters comes up over
  typing.** A card that opens unasked over a focused terminal or the composer
  takes the letter somebody was typing as its answer. A first-time explainer
  card, since removed, once saved a box's harness setup as the project's
  default when somebody typed "run tests" over it. That card needed two
  guards. It held keys until the keyboard was quiet, and its cursor moved
  only on the arrow keys. Both guards were removed with the card. Restore
  them before adding a new card that opens unasked.

- An addition is promised only when it is granted as one. A use part asked
  as an addition with a secret other than the one delivering its variable is
  granted as a replacement (`requestAnswer.useAs`); saying "replaces nothing"
  there misstates it, since a replacement clears the existing use grants.

- **Every step of the request dialog that can send keeps the read-to-end
  gate** (`requireEnd`, as `approvalDialog` sets it): a body longer than the
  window is scrolled to its end before anything sends, so what an approval
  replaces is never sent from below the fold. It holds nothing on a card that
  fits — it opens on the first frame — and no gate lifted on a draw stops a
  key typed ahead: Bubble Tea draws after every update. A first draft's
  drawn-once gate claimed to, and protected nothing.

- **A consent card names who is asking only from what they cannot set.**
  The asking box is `recordTitle` of the box on the request's own server
  (`boxLabel`), never `Sandbox.Name`: that carries the title and msg its
  program posts, and two servers can list one ID, so the box would word the
  card that decides what it receives.

- **A credential's own routes taken from a request are the exact hosts its
  allow routes name. Exclude host patterns.**
  (`newCredentialHosts`, ADR 26-11-11-857). A box can add a harmless-looking `GET *.com/favicon.ico`, to a narrow ask; stored from every
  host it named, the typed-in token had no ceiling of its own, or nearly none.

- Returning from the route editor restores the same approval card and
  invalidates the read state when the routes change. The new preview must be
  read before a decision can be sent.

- A form submitting asynchronous work installs its wait dialog synchronously
  before returning the command. An intermediate submit message leaves a gap
  for queued input to open another dialog, which that submit would overwrite.

- Approval scope choices cover existing and newly created credentials, and each
  approved part independently. Wider-scope previews expose every independent
  credential constraint list, without flattening them; showing only the first
  list hides a live ceiling. Keep the selected scope through create-and-approve
  as well as ordinary approval.

- Refresh a mutable client preference used by a command preview separately
  from the initial Session. Replaying sessionLoaded restores drafts and filters
  over current edits; freezing saved Git consent left a preview authorizing
  lend after the delivery had correctly reread a revoked preference.

- Observe an exec through its live fake attachment, not simply its newest one.
  Shell creation and exec listing can attach concurrently; the workspace closes
  the losing duplicate, which may be the last attachment the fake created.


## Palette overlays

- Route a whole-window modal's mouse before the workspace tree translates or
  consumes it. Marking the overlay in screen coordinates while dispatching in
  right-pane coordinates silently broke its controls beside the tree.
- A dimmed bare status line is not modal provenance: with no color it is the
  original line. Replace the trusted final row with a window-owned modal label
  while an overlay is up, and test that distinction in NO_COLOR.
- Budget the input's prompt and end cursor within the card content width.
  A wrapped query moves every result below the rows the mouse was marked for.
- Keep a palette's temporary reveal across the empty-workspace teardown that
  precedes opening its live result. Restore it on leaving that result, not on
  the intermediate close used to start its workspace.

- A box command keeps the server from its selected snapshot through every
  follow-up and stream. Use the required server-scoped data source; never
  recover a server from the current box-ID listing map. Two independent
  servers can share an ID, and a newer listing can arrive before the UI sees
  it. Workspace, selection and tool-cache identities include the server too.

- Choose lifetime alongside the credential before consent. Show the
  formatted route tables and binding consequences for the current selection
  on the same card. The read-to-end gate must account for edited routes and
  changes to credential, lifetime, scope and part decisions.
- Keep the two approval decisions independent in Advanced. A denied part
  sends neither scope nor override routes. A scope wider than the request
  requires a deliberate selection, and requested roles only describe the
  original ask.
- **The approval card lists every saved credential and explains the one it
  will not accept; it never drops one.** Filtered out, the secret the request
  named vanished without a word, leaving an unrelated `*`-routed one
  preselected as if it were the answer.
- **A consent card never advises raising a credential's ceiling to fit a
  request.** The routes are the asking box's, and a secret's own routes bound
  every box holding it: say what is asked beyond them, and leave widening to
  the person's judgement.
- **A card points back to a choice only when that choice can be taken.**
  The new-credential card's notice of a taken name (`takenNameNotice`)
  offers the secret holding it only when `cannotAnswer` passes it, the test
  the approval card accepts a credential by. A person is often on that card
  because that very secret cannot answer, and "go back and choose it" sent
  them after a credential they could not use.
- **An add/replace line names the scope `bindingplan` replaces, never just
  the asked variable** (`useMode`, `delegateMode`). A use part's replacement
  is the box's whole use of the credential, in every variable
  (`bindingplan.Use`): worded by the asked variable, it hid that a binding
  of the same secret in another variable goes.
- **A poll that returned nothing for a server is not that server saying
  "none".** `pollEveryServer` drops a server's last answer when a read fails,
  so a beat can come back short. Anything that compares one beat with the
  last (the bell's `attention.Seen`, a dismissal) must not take what went
  missing as gone and what comes back as new: the bell rang again for every
  request on a server that missed a beat until it remembered what it had
  seen.
- **A pool's `State` alone does not say what is happening to it now.** The
  server leaves `State` as it was when it accepts a delete, and clears the
  recorded error. Read `State` with `Removing` and `Message`
  (`Pool.removalFailed`). The Pools page once showed `failed` through the
  whole removal of a pool that had failed to create, and offered to retry a
  removal that had not failed.
- **A command the console offers to paste takes only validated words from a
  request.** A request's hosts, names and variables are the asking box's
  words, and a route host may hold quotes and shell punctuation (`';|$()`),
  so one goes into such a command only once checked as what it claims to be
  (`sshKeyHowTo` takes a host only when `sandboxconfig.SSHHostToken` passes
  it), and a placeholder stands in otherwise. Shown as text on a card it is
  only read; in a line to paste it runs on the person's machine (#2158, a
  second time after an import warning did the same with an archive's words).
