# Changelog

All notable changes to this project will be documented in this file.

## [Unreleased]

## [0.4.1] - 2026-12-02

### Added

- `drift --version` and `drift -v` print the installed version, like `drift version`.

### Fixed

- Comparing and remote editing now work when a project path goes through a symlink (such as `~/code -> /mnt/...` or macOS `/var -> /private/var`), where Git reports the resolved repository root.
- Pressing `R` (verify) in the diff view now reads every file pair even when local and remote sizes and modification times match, and unread metadata fast-path matches are no longer written to the baseline cache.
- FTP uploads no longer retry directory creation after a `421` connection-closing reply, and failed remote-editor session setup cleans up its cache handle and temporary session directory.

## [0.4.0] - 2026-12-01

Comparing and syncing wait far less on a slow connection: drift sends fewer requests,
runs several transfers at once and does not read files again that it already found
equal. The entries give the measurements at 20 ms per round trip.

### Added

- drift remembers which files a comparison found equal and does not read them again
  while their size and modification time stay the same on both sides. Before, every
  pair of files with the same size was downloaded on every comparison, also after
  each sync. The status line counts these files as "unchanged, not read again". At
  20 ms per round trip, comparing 400 unchanged files a second time took 0.65 s
  instead of 2.1 s. `R` in the diff reads every file again, for the rare change that
  keeps both size and time. The memory is a cache under `drift/baseline/` in the user
  cache directory and can be deleted at any time

### Changed

- comparing and uploading over SFTP needs far fewer round trips on a slow connection.
  A small file is read with two requests instead of up to thirteen, large files are
  compared and uploaded with many requests in flight instead of one 32 KiB packet per
  round trip, and 24 files are compared at once instead of 8. With 20 ms per round
  trip, comparing 400 unchanged files took 5.6 s instead of 16.3 s, and comparing or
  uploading one 16 MiB file well under a second instead of 11 s
- uploads check their target directory once per connection instead of once per file.
  Over FTP every upload used to send one `MKD` per path component: 200 small uploads
  five directories deep took 25.1 s instead of 48.8 s at 20 ms per round trip
- scanning a local folder starts one Git process per directory level instead of one
  per directory
- the comparison after a sync or a refresh keeps the open connection instead of
  logging in again. After a connection loss it still reconnects
- scanning a remote folder no longer lists directories that `.gitignore` excludes,
  such as caches or installed dependencies on the server. A project with 200 ignored
  remote directories took 0.45 s instead of 17.2 s to compare at 20 ms per round trip.
  The status line counts such a directory once instead of counting every file in it
- over SFTP the remote scan lists up to 16 directories at once and the comparison
  takes size and time of each file from those listings instead of asking again:
  comparing 400 unchanged files took 2.1 s instead of 5.5 s at 20 ms per round trip.
  FTP servers with MLSD save the same request per file
- over FTP a scan logs in further connections only when a folder has several
  subfolders; a single folder is scanned over the connection that is already open
- over FTP and FTPS a sync transfers up to four files at once, over as many logins:
  200 small uploads over FTPS took 8.3 s instead of 31.3 s at 20 ms per round trip.
  Scan, comparison and sync now share these connections instead of logging in anew
  for each, and a further connection closes again after 15 seconds without use. A
  server that refuses a further login is used with the connections there are. Losing
  any of the connections during a transfer ends the session
- over FTP and FTPS a file that exists only locally is settled by the listing the scan
  already made, instead of two further listings for each such file. Comparing 200
  new files before a first deployment took 2.5 s instead of 11.5 s over FTPS at 20 ms
  per round trip
- a sync over SFTP transfers up to 16 files at once instead of one after the other:
  200 small uploads took 2.0 s instead of 21.6 s at 20 ms per round trip. After a
  cancellation or a lost connection no further file starts; files already in
  transfer end on their own

## [0.3.1] - 2026-12-01

### Security

- a transfer over FTP or FTPS that was cut short on the way is no longer taken as
  complete. FTP marks the end of a file only by closing the data connection, and a
  TLS stream that stops without its closing alert still reads as a clean end. drift
  now compares what arrived with the size the server reports over the control
  connection. A shortened download leaves the local file as it was, a shortened
  upload is removed before it replaces its target, and a shortened read during a
  comparison is reported as an error, not as a difference. Remote editing checks its
  working copy the same way. Each download and each FTP upload costs one more request

### Fixed

- FTPS now works with servers that require a data connection to reuse the TLS session
  of its control connection. vsftpd and ProFTPD do so in their default configuration
  and answered every listing and transfer with an error such as "522 SSL connection
  failed: session reuse required". An upload over FTPS also needs one round trip less
- a transfer that was running when the connection was lost is listed among the sync
  errors again, marked "outcome unknown". The loss cancels the sync, and drift used
  to drop the error of the interrupted transfer with it, so nothing said that the
  file may or may not have arrived

## [0.3.0] - 2026-11-25

The first SFTP connection to a host that `~/.ssh/known_hosts` does not list now stops
at a prompt. Scripts that drive drift against a new host have to add its key first,
for example with `ssh-keyscan`.

### Changed

- **breaking:** drift asks before it trusts the key of an SSH host that
  `~/.ssh/known_hosts` does not list. It used to add the key without a question and
  go on to authenticate, so the first connection sent the password to whichever
  server answered. The prompt shows the address, the key type and the SHA-256
  fingerprint; `Reject` is selected by default, and the key can be trusted for the
  session or permanently. Hosts already in `known_hosts` connect as before
- drift no longer creates `~/.ssh/known_hosts` when it connects; the file is written
  only when a key is trusted permanently

### Fixed

- adding a host key to a `known_hosts` file without a final newline no longer joins
  the new entry onto the last line

## [0.2.2] - 2026-11-24

This release hardens drift against hostile servers and certificates; the entries
under Fixed describe the cases.

### Changed

- the certificate prompt shows the server, the problems and the SHA-256 fingerprint
  first and breaks the fingerprint between bytes. Subject, names and issuer follow
  under "Supplied by the server", with at most five rows each

### Fixed

- text from a certificate can no longer imitate a row or a button of the certificate
  prompt. A subject padded with spaces used to wrap onto rows that looked like a real
  `SHA-256:` row above the real one, and a click on certificate text that spelled a
  button label chose that button
- mouse clicks on the buttons of the certificate prompt land on the label; the
  clickable area was two cells too far to the right
- the fixed exclusions for `.git`, `.svn`, `.hg`, `node_modules`, `.idea` and `.vscode`
  ignore upper and lower case. On a case-insensitive filesystem, the default on macOS,
  a remote path through `.GIT` reached the real `.git` directory
- a directory listing fails with an error when an entry name contains `/` or is `..`.
  Such a name let a host add files from outside the compared folder to the comparison

## [0.2.1] - 2026-11-24

This release fixes two security issues, listed under Fixed. Updating is recommended
for everyone who syncs with hosts they do not fully control or works in projects
from other sources.

### Added

- releases come with ready-built archives for Linux and macOS on amd64 and arm64,
  a `checksums.txt` and a build provenance attestation; `drift` no longer needs Go
  to install
- a Homebrew cask: `brew install warikoda/tap/drift`

### Fixed

- security: Git no longer starts a program named in the project's own configuration.
  `git check-ignore` ran the command in `core.fsmonitor`, and Git accepted a project
  without `.git` as a repository once it held `HEAD`, `objects/`, `refs/` and `config`.
  A remote host could supply those four entries, so syncing them ran its command on
  the next comparison. drift now disables `core.fsmonitor` for its Git calls and treats
  such a directory as a project without a repository
- security: FTP and FTPS reject a path that contains a line break and show the file as
  a failed comparison. The rest of the name used to reach the server as a separate FTP
  command, so a hostile directory name in the project could delete or rename remote
  files during a comparison, before any sync was confirmed

### Removed

- the paused Rust desktop port, its CI jobs, Makefile targets, design documents and
  the Go tests that checked store compatibility with it; the TUI is the only drift
  application

## [0.2.0] - 2026-11-20

With this release the Go TUI leaves beta. Rust/GPUI development remains paused;
there is no GUI release in this version. Images were checked by hand in Ghostty
and foot; GNOME Terminal and tmux are untested.

### Added

- the file preview (`p`) shows PNG, JPEG, GIF, WebP, BMP and TIFF images: in full
  resolution in Kitty and Ghostty, as half blocks in other terminals with true colour;
  terminals without true colour show the format and dimensions instead of "binary file"
- the diff view shows image files side by side at one common scale, names their format
  and dimensions in every terminal, and marks images that differ only in their bytes
- `DRIFT_IMAGES=off|kitty|blocks` overrides terminal detection, for example inside tmux;
  `drift image-test [image]` shows how the terminal draws images
- `/` on the dashboard filters projects by name, slug or path; number keys and
  project actions use the filtered list, and `Esc` clears the filter before leaving
  the dashboard
- terminals shorter than 20 rows get a compact dashboard header with more room for
  projects
- the browser and diff headers show the project name together with the host and
  its connection state (`Connected`, `Connecting`, `Disconnected`)

### Changed

- the diff file title names the planned action and its target, for example
  `Upload → staging`; a separate line labels `Before` and `After`, which describe the
  diff rows, not the transfer direction
- the diff status bar counts planned uploads, downloads and deletions, keeping local
  and remote deletions apart and leaving out empty scope counters
- key hints in the browser and diff status bars follow the current mode and drop
  lower-priority hints in narrow terminals instead of truncating status messages;
  help or the key that closes the current mode always stays visible
- secondary text and hunk headers have more contrast in all palettes, and the entry
  under the browser cursor is bold instead of coloured like a warning
- the dashboard shows the new drift logo: the wordmark when it fits, the icon otherwise
- the README is shorter; key bindings, diff details, remote editing and the
  configuration reference moved to `docs/guide/`

### Fixed

- selecting a directory that contains mappings but is not mapped itself now also
  finds remote-only files below those mappings
- an unreadable directory elsewhere in the project no longer prevents opening it;
  gitignore classification runs on demand instead of scanning the whole project first
- a refresh reclassifies marked paths in collapsed directories and remote-only marks,
  including marks added while the refresh is running

## [0.2.0-beta.2] - 2026-11-09

This release updates the Go TUI. Rust/GPUI development remains paused; there is
no GUI release in this version. Manual terminal/GUI acceptance checks for the
external editor remain open; automated tests cover real SFTP, FTP and FTPS
connections and editor subprocesses.

### Added

- the diff file list groups files by directory and shows each comparison's status
  and added/removed line counts beside the planned sync action; `<` / `>` resize it
  for the session
- the diff pane's file title fits on one line with relative path, status, line counts
  and before/after orientation; `f` shows the full local and remote paths
- an all-files diff view (`m`, or `[ui.diff] continuous = true`) shows every file
  below its own title in one scrollable list; the file at the top is the target of
  the sync keys, and `z` folds a file to its title
- `L` reveals ten more unchanged lines at the first fold in view, and `+` / `-` change
  the context around every change for the session; both survive a refresh
- hunk headers show the nearest preceding function-like line (Git's default rule) or
  Markdown heading from the already loaded comparison
- the diff view wraps long lines by default, between grapheme clusters, in unified and
  split layouts and in the all-files view; `w` switches it off for the session and
  `[ui.diff] wrap = false` restores clipped lines with horizontal scrolling
- files with a changed line of 4 KiB or more open as a summary; `o` shows the diff,
  without changing the file's sync action
- `]` / `[` hunk navigation continues across files, skipping comparisons without
  textual hunks and stopping at the first/last file without wrapping
- optional split and responsive auto diff layouts (`v`), horizontal code scrolling
  with arrow keys, and diff help (`?`); initial layout is a global `[ui.diff]` preference
- optional, asynchronous Chroma syntax highlighting (`ui.diff.syntax = true`),
  with a single-entry token cache and plain-text fallback for unknown or oversized files
- bounded, asynchronous intraline emphasis for related replacement lines
- diff reading positions and unchanged expanded context survive file navigation
  and refresh without restoring transfer decisions
- `e` in the remote browser opens the current file in a globally configured external
  terminal or GUI editor, including Nano, Neovim, Zed and VS Code; GUI launchers need
  a wait option
- remote editing uses a private, size-limited cache working copy, explicit upload
  confirmation and byte-content conflict checks without changing the local project
  file; errors and unknown transfer outcomes retain the copy without automatic retry
- the Rust config store preserves the TUI's optional `[editor]` section during host
  management writes, without adding an editor feature to the paused GUI
- configuration and project writes use a shared process lock and reject stale
  host edits instead of overwriting another drift instance's changes

### Changed

- comparisons are ordered as a directory tree instead of scan order, so local-only
  files appear next to their directory instead of at the end
- the diff status bar's `+`/`-` counts follow the preview direction, matching the
  diff rows during upload previews
- local directory expansion, refresh and project switching run asynchronously;
  cancelled or superseded results cannot replace the active browser session
- remote browser rows are projected once per frame, reducing rendering work for
  large directories

### Fixed

- `h` collapses expanded context directly below a hunk header at the top of the view
- word and syntax highlighting of a previously visited file is reused instead of
  recomputed when returning to it
- diff gutters fit five- and six-digit line numbers, tabs follow terminal-cell
  widths for Unicode, and narrow diff rows stay within the pane
- folded diff rows are cached instead of rebuilt on each frame
- ignore classification outside Git repositories now works with translated Git
  messages; classifier Git commands use a private C locale without changing the
  application or external editor environment (#56)
- filenames, paths and error messages escape terminal control characters; help
  and sync-error overlays consume input without triggering browser actions
- host edits invalidate obsolete connections and remote marks; project path
  edits replace the browser only after the new session is ready
- completed deletions and transfers reconcile browser marks and refresh the local
  tree, including confirmed deletions before cancellation or connection loss
- text inputs move and delete by grapheme cluster; browser and form widths use
  terminal cells for Unicode and keep narrow panes within their bounds
- remote directory reads time out after 30 seconds and support cancellation;
  cancelled connection setup retains the cancellation result
- project-to-server promotion rolls back the global write if the project write
  fails, and reports rollback failures
- SFTP reads preserve close errors, SSH-agent fallback sockets close with their
  connections, and FTP timestamp failures remain visible unless the server
  explicitly reports the command as unsupported

## [0.2.0-beta.1] - 2026-09-28

First beta. The beta phase focuses on real-world SFTP/FTP/FTPS deployments, sync
failure handling, and configuration stability. It is not a 1.0 stability guarantee.

**Upgrading:** with a project open, global hosts are no longer offered as sync
targets on their own. In each project that used a global host directly, open the
host manager (`H`) and link it with `l`. See "Sharing a server between projects" in
the README.

### Added

- project hosts can link a global server with `server = "<name>"`: the connection comes from the server, `root_path` and `mappings` stay with the project host, so projects on one machine share one set of credentials
- `l` in the host manager links a global server or a host of another project; a host of another project becomes a global server after confirmation and its project keeps it as a link
- saving a project host whose hostname, port, user and protocol match a server or another project's host offers to link that one instead
- a manual test kit for SFTP and FTPS: `scripts/manual-test/mt.sh` runs local servers in Docker and an isolated drift session, `docs/manual-testing.md` is the checklist

### Changed

- **breaking:** with a project open, global hosts are no longer sync targets on their own. They are servers that project hosts link to. Without an open project, global hosts remain directly available
- a global server that project hosts link cannot be deleted or renamed; the error names the linking projects
- connecting to a host keeps the keyboard focus in the active pane instead of moving it to the remote side
- the host selector moves with the arrow keys and `Ctrl+N` / `Ctrl+P`, so `j` and `k` can be typed into its filter
- a comparison without differences or without files shows a notice instead of an empty file list; addition and removal colours appear only for files with a planned sync action
- removing a project also deletes its store with hosts, mappings and credentials, so a later project with the same slug cannot inherit them
- two registered projects can no longer share one path
- log files are created with mode `600`
- `drift version` reports `dev-<rev>-dirty` for a build from a modified worktree

### Fixed

- staging files left behind by an interrupted upload or download no longer appear in comparisons, so "sync all" can no longer download or delete a partial file
- a failed connection while loading a comparison no longer crashes drift; wrong credentials, unreachable hosts and unknown FTPS certificates are reported, and the certificate prompt opens as intended
- a failed host deletion in the host manager is now shown in its status line instead of being discarded
- a remote preview could stay busy for good; previews now time out after 30 seconds, closing one releases its connection, and a preview from the previous project can no longer appear after switching
- cancelling a running comparison, upload or download now interrupts it instead of only hiding it
- a normal file error during sync no longer marks the whole connection as lost
- bulk sync errors survive a scope reload, and a successfully deleted selection no longer comes back as a comparison error
- FTP and FTPS hosts without a port use 21 instead of 22, and saving a host no longer writes the inherited `[defaults]` into its record
- SFTP connects to raw IPv6 addresses
- a host with an empty `root_path` uses `/` on both the browse and the sync side
- FIFOs, sockets and devices in the project are skipped instead of blocking the diff, and remote symlinks are no longer downloaded as files
- an SSH agent that stops answering no longer blocks connecting, and a host connection test no longer hangs on the root listing
- a failed write of the config or the project registry no longer leaves the running session out of step with the disk; the registry is written atomically, and a failed reload keeps the last valid project list
- filter highlighting no longer corrupts output or panics on Unicode, and backspace in the browser filter removes a whole character
- the left arrow in the host form steps the protocol back, single-line fields drop pasted control characters, and a project name of only spaces is rejected
- the host manager keeps the selected host visible and does not scroll between two clicks, and the host selector no longer panics in a very narrow terminal

## [0.1.8-alpha] - 2026-09-12

### Added

- collapsed browser directories show the number of marked descendants, separately for local and remote selections
- independent browser toggles for hidden (`.`) and gitignored (`I`) entries, with `[ui] show_hidden` and `show_ignored` initial preferences
- Git-compatible ignore handling for recursive comparisons: hidden files remain in scope, gitignored paths are skipped symmetrically on local and remote sides, directly selected ignored files are allowed, and the diff view can rebuild one operation with ignored paths included (`i`)
- sync-scope counts in the diff status, including hidden pairs, ignored skips, fixed exclusions, and direct ignored-file exceptions
- protocol keep-alive for FTP/FTPS and SFTP, enabled at a 60-second interval by default; per-host `keep_alive_interval` sets the interval, and the host form provides a `Disable keep-alive` switch that hides the interval field when disabled
- connection-loss notifications in the browser and diff, including while a modal is open; failed connections block further sync operations without automatically reconnecting or retrying transfers

- `c` copies the complete loaded file preview to the terminal clipboard without line numbers or display wrapping; while a preview is open, drift releases the mouse to the terminal so its text can also be selected directly
- FTPS certificate failures now open a modal with the endpoint, verification problems, certificate identity, validity, and SHA-256 fingerprint. The exact certificate can be trusted for the current process or permanently in `~/.config/drift/trusted-certificates.toml`
- `r` on an FTPS host in the host manager resets its session and persistent certificate trust after confirmation

### Changed

- **breaking:** Git must be installed to evaluate ignore rules, including outside repositories; evaluation failures stop the operation rather than expanding its scope
- key hints use directory/primary coloring consistently across screens, forms, modals, and status messages, including the brackets; descriptions keep their normal or warning/error style
- browser visibility hints now highlight enabled filters without on/off text; narrow terminals show fewer complete key hints and retain help
- the active browser pane has a highlighted title, arrow, and separators; empty browser and finder views distinguish empty folders, filter misses, and hidden entries
- the current browser entry uses theme yellow; Omarchy directory colors use theme blue independently of the accent and file foreground colors
- `make install` and `make update` now use Go's install directory: `$GOBIN`, or
  `$GOPATH/bin` when unset, instead of forcing `~/.local/bin`
- connection tests now list the configured remote root, so FTPS data-channel certificate failures are checked as well as the control connection
- certificate trust applies only to the exact hostname, port, fingerprint, and displayed problem set. Certificate changes ask again, and failed sync writes are never retried automatically

### Fixed

- comparing a local folder that is missing remotely no longer adds a folder error when the remote absence can be verified; ambiguous FTP `550` errors remain errors instead of implying a missing file
- one-sided binary and empty-file summaries now identify the missing side instead of showing a year-0001 timestamp or claiming the files are identical
- browser filtering now uses the same visible row projection for keyboard, mouse, preview, bulk selection, and rendering, so an action cannot target a hidden backing entry
- ignored remote-only files no longer appear as missing local files and cannot produce accidental download or delete decisions
- opening a directory near the bottom of the local or remote browser now scrolls enough to show all newly loaded children when they fit, or keeps the directory at the top when they do not
- a running connect or sync could only be hidden, not stopped. Esc still hides the overlay. `q` and `Ctrl+C` cancel it. Files already transferred stay, remaining work is skipped. A hidden overlay keeps `[q] cancel` on the status line
- unified diff `@@` headers sat after their context lines, so a hunk starting at line 1 showed a block of unchanged lines and then the marker. The header is the first row of the hunk now, with context underneath
- tabbing through the diff file list could punch large black holes in the layout when a file used CRLF line endings. A leftover `\r` sent the terminal cursor back to column 0, so the padded diff background painted over the file list. Line splits now drop CR, and the renderer ignores any that remain
- a directory marked in the remote pane of an FTP or FTPS host ended up in the diff view as a file, with a red "is a directory" where the diff belongs, instead of being expanded into the files below it. `Stat` treated a successful `SIZE` as proof of a file, but vsftpd, ProFTPD and others answer `SIZE` for directories too. It asks `MLST` first now, which reports the entry type. One command also replaces `SIZE` plus `MDTM`, and its timestamps have second precision, so the diff loader skips more downloads on files that match. Servers without `MLST` keep the old behaviour and the old ambiguity
- delayed FTPS certificate failures from directory listings, previews, comparisons, extra workers, and sync operations now retain their typed error instead of being hidden as a missing file, reduced parallelism, or plain display text

### Removed

- **breaking:** the per-host `insecure_tls` option and host-form toggle. Existing TOML entries are ignored and grant no trust; use the fingerprint-bound certificate prompt instead
- **breaking:** the migration path for configuration from 0.1.6-alpha and earlier. drift no longer reads `<project>/.drift/config.toml`, `~/.config/drift/secrets.toml` or `~/.config/drift/access.toml`. 0.1.7-alpha is the release that moves them into the project store, so an installation coming from 0.1.6-alpha or earlier has to run 0.1.7-alpha once per project before upgrading; skipping it leaves those hosts in files nothing reads
- `internal/config/gitguard.go` and the notice about a committed project config still holding its password in git history, along with the status-line warning they fed

## [0.1.7-alpha] - 2026-09-03

### Changed

- **breaking:** nothing is stored in the project directory any more. A project's hosts and mappings live in `~/.config/drift/projects/<slug>.toml` (mode `600`), named after its registry slug. No `.drift/`, nothing to add to `.gitignore`, nothing to commit by accident
- **breaking:** which project a directory belongs to is the registry's answer now — the registered project whose path is the directory or a parent of it, longest match first. Registering a project is what gives a directory hosts of its own, and an older drift will not find a migrated project at all, because its lookup walks up for a file that is gone
- mappings no longer travel with a clone. That is the point of the change and the cost of it: every developer enters them once per machine, and moving a directory in the repo no longer has a commit that fixes the mapping for everyone
- config files are replaced atomically (temporary file, then rename), so an interrupted write leaves either the old file or the new one
- saving one project host no longer rewrites the others' records: `[defaults]` values stay in `[defaults]` instead of being baked into every host
- empty fields and zero ports are omitted from written config files
- `~/.config/drift/` is created with mode `700` instead of `755`

### Added

- drift offers to register a repository that no project covers, suggesting the repository root instead of the subdirectory you happened to start in; `n` on the dashboard prefills the same
- configuration from older versions is migrated on startup and on project switch: `.drift/config.toml` in the project, `~/.config/drift/secrets.toml` (0.1.6-alpha) and `~/.config/drift/access.toml`, all folded into the project store, then removed. `.drift/` goes with them when nothing but drift's own `.gitignore` is left in it; a `.drift/` holding anything else is left alone
- the migration reports what moved, and says once that a committed `.drift/config.toml` still has its password in the repository's history, where deleting the file later does not reach it
- an unregistered directory with a leftover `.drift/config.toml` is offered for registration first, since the store is named after the slug; answering `y` registers and migrates in one go
- drift stays in the working directory instead of reopening the last project when that directory is one it can offer to register, so the offer is not hidden

### Fixed

- `go test ./...` wrote into the developer's real `~/.config/drift`, because storing a host reaches the config directory and several tests did not isolate `$XDG_CONFIG_HOME`

## [0.1.6-alpha] — never released

Prepared but never tagged, and superseded by 0.1.7-alpha before it was. It moved
credentials into `~/.config/drift/secrets.toml` and kept a committable project
config; 0.1.7-alpha moves the whole project config out of the repository
instead, which reverses the part of this that users would have seen. Kept here
because the repository went through it, and because 0.1.7-alpha migrates a
`secrets.toml` written by a build from this period.

- project host credentials in `~/.config/drift/secrets.toml` (mode `600`), keyed by project root and host name, instead of `.drift/config.toml`
- credentials still in a `.drift/config.toml` moved into that store on startup, with a status-line report of where they went and whether git could reach the file they came from
- empty `auth` fields no longer written to config files
- the post-save warning about a git-reachable project config from 0.1.5-alpha removed

## [0.1.5-alpha] - 2026-09-03

### Added

- writing a project host creates `.drift/.gitignore` (ignoring `config.toml`) so credentials cannot be committed by accident; an existing `.gitignore` is left alone
- drift warns in the status line when `.drift/config.toml` stores a literal password or passphrase and git can still reach it — checked on startup and after each save, dismissed with `Esc`
- unified diff folds unchanged stretches behind `@@` hunk headers, keeping three lines of context: `Enter`/`l` toggles the first fold in view, `h` collapses the one at the top of the viewport, `c` toggles every fold in the file, and a click on a fold marker toggles it

### Changed

- `.drift/` is created with mode `700` instead of `755`
- `[` / `]` walk the hunk headers of the folded view instead of re-deriving hunk starts from the line list

### Fixed

- project switcher treats digit keys as search input instead of jumping to the n-th row

## [0.1.4-alpha] - 2026-09-02

### Added

- project switcher (`P` in the browser): filter by name/slug/path, Esc returns to the current session, `m` opens the dashboard to manage entries
- last-opened project is recorded and restored when `drift` starts outside a project; `--dashboard` still forces the list
- `drift open` accepts a unique name or slug, not only an exact slug
- mouse support on the project dashboard (click to select, double click to open, wheel moves the cursor)
- mouse support in the file browser, diff view and host manager: the wheel scrolls the pane under the pointer, a click moves the cursor and focuses that pane, and a double click performs the row's action (expand a local directory, open a remote one, cycle a file's sync direction, edit a host)
- clicking a browser pane label focuses that pane; the fuzzy finder supports wheel and click, with a double click marking a result
- mouse reporting can be turned off with `--no-mouse`, `DRIFT_NO_MOUSE=1`, or `[ui] mouse = false` in the global config — it otherwise takes the terminal's own text selection away (`Shift`+Click restores it per selection)

### Changed

- dashboard Esc returns to the browser when the dashboard was opened from the project switcher; `q` still quits
- dashboard project names grow with the terminal instead of clipping at 18 characters
- browser header shows the registered project name next to the path
- project list sorts by last opened, then name
- diff viewer shows a unified single-pane diff instead of side-by-side local/remote columns
- diff viewer places the file list on the left and the unified diff on the right

### Fixed

- host manager rendered two lines more than the terminal had, because each section header emitted a blank line the row budget never counted; the status bar was pushed off screen
- stale diff results from an abandoned load (switched project or host) no longer overwrite the current view
- FTP directory walker could deadlock when listings ran in parallel
- local reads, writes and deletes stay inside the project root, including when a path walks through a symlink

## [0.1.3-alpha] - 2026-07-30

### Added

- project-wide fuzzy file finder in the browser (`f`): search the whole project and multi-select files to mark for sync (powered by `sahilm/fuzzy`); results show the filename first with the directory dimmed alongside so look-alike names stay distinguishable
- project dashboard: optional TUI landing screen listing registered projects
- pick a project to re-root drift into it (loads its config, opens the browser there)
- project registry stored in `~/.config/drift/projects.toml` (`internal/project`)
- dashboard actions: open, new, edit, remove, archive/unarchive, toggle archived
- CLI: `drift dash`, `drift open <slug>`, `drift projects list|add|edit|remove|archive`
- start flags `--dashboard` / `--no-dashboard`; dashboard auto-shows outside a project when projects exist
- press `P` in the browser to return to the dashboard
- when started inside an unregistered `.drift` project, drift offers to register it (`[y]` / `[n]`)
- per-host `insecure_tls` option for ftps hosts with self-signed/mismatched certificates (host form toggle + config field)
- diff viewer shows the active file's full local source and remote target path in the column labels
- diff viewer marks removed (`-`) and added (`+`) lines with git-style gutter signs for clearer reading
- diff viewer pairs changed lines side-by-side on one row (old left / new right) instead of separate rows
- diff colouring is now sync-direction-aware: on upload local changes show as additions, on download remote changes do
- redesigned dashboard with a centered DRIFT banner, project list and bottom action bar
- quick-open projects from the dashboard with number keys `1`–`9`
- browser status bar / help now lists `[H]hosts` and `[P]projects` (return to the dashboard from inside a project)
- diff viewer supports line, half-page, full-page, and start/end scrolling within the selected file

### Changed

- extract the form text-input widget into `internal/tui/textfield` (shared by host and project forms)
- keep synchronized diff scrolling within the visible viewport after refreshes, file changes, hunk jumps, and terminal resizes; add `Home` / `End` navigation

## [0.1.2-alpha] - 2026-04-19

### Changed

- make path mapping segment-safe to avoid false matches on similar prefixes
- distinguish real missing files from other stat/protocol errors during diffing
- keep non-not-found errors visible instead of treating them as missing files
- move sync decision logic from `diffview` into `internal/sync`
- process hosts and marked paths deterministically for more stable behavior

## [0.1.1-alpha] - 2026-04-18

### Changed

- improve drift version output for builds installed via `go install`
- keep showing injected versions for release builds
- fall back to Go build metadata for tagged installs
