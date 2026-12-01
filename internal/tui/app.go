package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/WariKoda/drift/internal/app"
	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/log"
	"github.com/WariKoda/drift/internal/progress"
	"github.com/WariKoda/drift/internal/project"
	"github.com/WariKoda/drift/internal/remote"
	"github.com/WariKoda/drift/internal/styles"
	internalsync "github.com/WariKoda/drift/internal/sync"
	"github.com/WariKoda/drift/internal/termimage"
	"github.com/WariKoda/drift/internal/tlstrust"
	"github.com/WariKoda/drift/internal/tui/browser"
	"github.com/WariKoda/drift/internal/tui/certtrust"
	"github.com/WariKoda/drift/internal/tui/dashboard"
	"github.com/WariKoda/drift/internal/tui/diffview"
	"github.com/WariKoda/drift/internal/tui/hostform"
	"github.com/WariKoda/drift/internal/tui/hostkeytrust"
	"github.com/WariKoda/drift/internal/tui/hostmanager"
	"github.com/WariKoda/drift/internal/tui/hostselector"
	"github.com/WariKoda/drift/internal/tui/loading"
	mousepkg "github.com/WariKoda/drift/internal/tui/mouse"
	"github.com/WariKoda/drift/internal/tui/projectform"
	"github.com/WariKoda/drift/internal/tui/projectselector"
	"github.com/WariKoda/drift/internal/tui/remoteeditor"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type networkActivity int

const (
	activityNone networkActivity = iota
	activityRemoteLoad
	activityDiffLoad
	activityHostTest
	activityDiffView
	activityRemoteEdit
)

// App is the root bubbletea Model.
type App struct {
	state         AppState
	browser       browser.Model
	hostManager   hostmanager.Model
	hostForm      hostform.Model
	hostSel       hostselector.Model
	diffView      diffview.Model
	remoteEditor  remoteeditor.Model
	editRequest   *remoteEditorRequest
	loader        loading.Model
	activity      networkActivity
	globalError   string
	mouseEnabled  bool
	images        *termimage.Output // nil or disabled: no inline images
	baselineDir   string            // empty: comparisons remember nothing
	trust         *tlstrust.Manager
	certPrompt    *certtrust.Model
	hostKeyPrompt *hostkeytrust.Model
	pendingTrust  *pendingTrustOperation
	trustSaving   bool
	trustWriteSeq uint64

	connectionSeq    uint64
	connectionCancel context.CancelFunc

	dashboard      dashboard.Model
	projectForm    projectform.Model
	projectSel     projectselector.Model
	projectSeq     uint64
	projectRequest *projectOpenRequest

	// diffRequest is the ID of the diff request whose result the app still
	// wants; 0 means none is pending. diffSeq issues those IDs. Results of
	// abandoned requests are discarded instead of being applied to whatever
	// state the app has moved on to.
	diffRequest       uint64
	diffSeq           uint64
	pendingDiffStatus string
	pendingDiffErrors []internalsync.Failure
	pendingDiffView   *diffview.ViewSnapshot
	pendingDiffViewID uint64

	store    *project.Store
	registry *project.Registry
}

// New creates a fully initialised App. When initial is ScreenDashboard the app
// starts on the project dashboard; otherwise it opens the file browser in
// workDir (the classic behaviour). store and reg may be nil when the registry
// is unavailable — the dashboard is then simply unreachable.
func New(workDir string, cfg *config.MergedConfig, store *project.Store, reg *project.Registry, initial Screen, mouseEnabled bool, images *termimage.Output) (App, error) {
	a := App{
		state: AppState{
			Screen:     initial,
			WorkingDir: workDir,
			Config:     cfg,
		},
		store:        store,
		registry:     reg,
		mouseEnabled: mouseEnabled,
		images:       images,
		trust:        tlstrust.NewManager(),
	}

	if initial == ScreenDashboard {
		a.dashboard = dashboard.New(reg, 0, 0)
		return a, nil
	}

	b, err := browser.New(workDir)
	if err != nil {
		return App{}, err
	}
	a.browser = b
	a.browser.SetConfig(cfg)
	a.browser.SetMouseEnabled(mouseEnabled)
	a.browser.SetImages(images)
	a.browser.SetTrustManager(a.trust)
	a.state.Selection = b.Selection
	a.state.RemoteSelection = b.RemoteSelection
	a.bindActiveProject(workDir, cfg)
	if a.state.ActiveProject != nil {
		a.recordOpened(a.state.ActiveProject.Slug)
	}

	if root, ok := registerCandidate(workDir, cfg, reg); ok {
		a.state.Screen = ScreenRegisterPrompt
		a.state.PendingRegisterPath = root
		a.state.PendingRegisterName = filepath.Base(root)
	}
	return a, nil
}

// registerCandidate reports which directory drift should offer to register, if
// any: the repository the user is in, when no registry entry covers it.
//
// Registering is the only way into a project store, so this prompt is what
// gives a directory hosts of its own. A directory already inside a registered
// project never qualifies, and neither does one that is not a repository —
// drift has nothing to offer there.
func registerCandidate(workDir string, cfg *config.MergedConfig, reg *project.Registry) (string, bool) {
	if cfg == nil || reg == nil || cfg.ProjectSlug != "" {
		return "", false
	}
	if root, ok := project.GitRoot(workDir); ok && !reg.HasPath(root) {
		return root, true
	}
	return "", false
}

// registerPending adds the pending project to the registry and persists it.
func (a *App) registerPending() error {
	now := time.Now().UTC()
	var p project.Project
	if err := a.persist(nil, func(reg *project.Registry) error {
		p = project.Project{
			Slug:      reg.UniqueSlug(project.Slugify(a.state.PendingRegisterName)),
			Name:      a.state.PendingRegisterName,
			Path:      a.state.PendingRegisterPath,
			CreatedAt: now,
			UpdatedAt: now,
			OpenedAt:  now,
		}
		return reg.Add(p)
	}); err != nil {
		return err
	}
	pc := p
	a.state.ActiveProject = &pc
	a.browser.SetProjectName(p.Name)
	return nil
}

func (a App) Init() tea.Cmd {
	if a.state.Screen == ScreenDashboard {
		return a.dashboard.Init()
	}
	return a.browser.Init()
}

func (a *App) startNetworkActivity(kind networkActivity, label string, tracker *progress.Tracker) tea.Cmd {
	a.activity = kind
	a.globalError = ""
	return a.loader.Start(label, tracker)
}

func (a *App) finishNetworkActivity(kind networkActivity) {
	if a.activity != kind {
		return
	}
	a.loader.Finish()
	a.activity = activityNone
}

func isActivityCancelKey(key tea.KeyMsg) bool {
	switch key.String() {
	case "ctrl+c", "q":
		return true
	default:
		return false
	}
}

// cancelNetworkActivity stops the current connect/sync. Files already written
// stay written; remaining work is skipped. Late results are discarded.
func (a *App) cancelNetworkActivity() {
	if !a.loader.Active() {
		return
	}
	kind := a.activity
	log.Info("cancelled network activity")
	a.loader.Cancel()
	a.activity = activityNone
	switch kind {
	case activityDiffLoad:
		a.diffRequest = 0
		a.pendingDiffView, a.pendingDiffViewID = nil, 0
	case activityRemoteLoad:
		a.browser.CancelRemote()
	case activityHostTest:
		a.hostManager.CancelTest()
	case activityDiffView:
		a.diffView.CancelActivity()
	case activityRemoteEdit:
		a.remoteEditor.CancelActivity()
	}
}

// beginDiffRequest issues the ID for a new diff request and makes it the only
// one whose result the app will accept.
func (a *App) beginDiffRequest() uint64 {
	a.pendingDiffView, a.pendingDiffViewID = nil, 0
	a.diffSeq++
	a.diffRequest = a.diffSeq
	return a.diffRequest
}

// abandonDiffRequest gives up on the pending diff request. Its result is
// discarded and its connection closed once it arrives.
func (a *App) abandonDiffRequest() {
	a.pendingDiffView, a.pendingDiffViewID = nil, 0
	if a.diffRequest == 0 {
		return
	}
	a.diffRequest = 0
	if a.activity == activityDiffLoad {
		a.loader.Cancel()
		a.activity = activityNone
	}
}

// loadRequest compares the current selections against host. conn is an
// optional open connection that the load takes over; required is set only for
// the first retry after a certificate prompt.
func (a App) loadRequest(host config.Host, conn remote.Client, required *tlstrust.Challenge) app.LoadRequest {
	return app.LoadRequest{
		Host:        host,
		Config:      a.state.Config,
		Local:       a.state.Selection,
		Remote:      a.state.RemoteSelection,
		Options:     a.state.ScopeOptions,
		Conn:        conn,
		Trust:       a.trust,
		Required:    required,
		BaselineDir: a.baselineDir,
	}
}

// SetBaselineDir sets where comparisons remember which files were equal, so
// that the next one does not read unchanged files again. Without it every
// comparison reads every pair.
func (a *App) SetBaselineDir(dir string) { a.baselineDir = dir }

// acceptsDiffResult reports whether a result with requestID belongs to the
// request the app is still waiting for.
func (a App) acceptsDiffResult(requestID uint64) bool {
	return requestID != 0 && requestID == a.diffRequest
}

func (a App) blocksNetworkKey(key tea.KeyMsg) bool {
	switch a.state.Screen {
	case ScreenBrowser:
		return a.browser.StartsNetworkOperation(key)
	case ScreenHostManager:
		return a.hostManager.StartsNetworkOperation(key)
	case ScreenHostSelector:
		return key.String() == "enter"
	default:
		return false
	}
}

func (a App) blocksQuitKey(key tea.KeyMsg) bool {
	if key.String() != "q" {
		return false
	}
	return a.state.Screen == ScreenBrowser || a.state.Screen == ScreenDashboard
}

// adoptRegisteredProject points the loaded config at the project that was just
// registered, so its store is in reach without a restart. Until it runs there
// is no slug, and a project host could not be saved anywhere.
func (a *App) adoptRegisteredProject() {
	if a.state.Config == nil || a.state.ActiveProject == nil {
		return
	}
	cfg, err := config.Load(a.state.ActiveProject.Path, a.state.ActiveProject.Slug)
	if err != nil {
		a.globalError = "Reading the new project's config failed: " + err.Error()
		log.Error("load after register failed", "slug", a.state.ActiveProject.Slug, "err", err)
		return
	}
	a.state.Config = cfg
	a.hostManager = hostmanager.New(cfg, a.state.TermWidth, a.state.TermHeight)
	a.hostManager.SetTrustManager(a.trust)
}

func (a App) currentSlug() string {
	if a.state.ActiveProject == nil {
		return ""
	}
	return a.state.ActiveProject.Slug
}

// bindActiveProject sets ActiveProject and the browser header from the registry.
func (a *App) bindActiveProject(workDir string, cfg *config.MergedConfig) {
	if a.registry == nil {
		return
	}
	var p *project.Project
	if cfg != nil && cfg.ProjectRoot != "" {
		p = a.registry.FindByPath(cfg.ProjectRoot)
	}
	if p == nil {
		p = a.registry.FindByPath(workDir)
	}
	if p == nil {
		return
	}
	pc := *p
	a.state.ActiveProject = &pc
	a.browser.SetProjectName(p.Name)
}

// recordOpened stamps OpenedAt and persists it. A save failure is logged and
// does not undo the open. It also leaves the registry snapshot unchanged.
func (a *App) recordOpened(slug string) {
	if a.registry == nil || a.store == nil || slug == "" {
		return
	}
	if err := a.persist(nil, func(reg *project.Registry) error {
		existing := reg.Find(slug)
		if existing == nil {
			return fmt.Errorf("project %q not found", slug)
		}
		existing.OpenedAt = time.Now().UTC()
		return nil
	}); err != nil {
		log.Error("could not persist last-opened", "err", err, "slug", slug)
		return
	}
	if existing := a.registry.Find(slug); existing != nil {
		pc := *existing
		a.state.ActiveProject = &pc
	}
}

// reloadRegistry replaces the in-memory snapshot only after a successful read.
func (a *App) reloadRegistry() error {
	if a.store == nil || a.registry == nil {
		return fmt.Errorf("project registry is unavailable")
	}
	reg, err := a.store.Load()
	if err != nil {
		return fmt.Errorf("read %s: %w", a.store.Path(), err)
	}
	a.registry = reg
	return nil
}

// openPicker shows the project switcher over the current browser session.
// Remote pane and in-flight diffs stay; they are torn down only by openProject.
func (a *App) openPicker() error {
	if err := a.reloadRegistry(); err != nil {
		return err
	}
	a.projectSel = projectselector.New(
		a.registry.Active(), a.currentSlug(),
		a.state.TermWidth, a.state.TermHeight,
	)
	a.state.Screen = ScreenProjectSelector
	return nil
}

// openDashboard shows the project CRUD screen. When returnable is true, Esc
// comes back to the browser instead of quitting.
func (a *App) openDashboard(returnable bool) {
	if a.registry == nil {
		return
	}
	a.dashboard.Refresh(a.registry)
	a.dashboard.SetSize(a.state.TermWidth, a.state.TermHeight)
	a.dashboard.SetReturnable(returnable)
	a.state.Screen = ScreenDashboard
}

func (a *App) saveProjectForm(msg projectform.MsgProjectSaved) error {
	path, err := project.ExpandPath(msg.Path)
	if err != nil {
		return err
	}
	now := time.Now().UTC()

	if msg.OldSlug == "" {
		return a.persist(nil, func(reg *project.Registry) error {
			return reg.Add(project.Project{
				Slug:      reg.UniqueSlug(project.Slugify(msg.Name)),
				Name:      msg.Name,
				Path:      path,
				CreatedAt: now,
				UpdatedAt: now,
			})
		})
	}

	existing := a.registry.Find(msg.OldSlug)
	if existing == nil {
		return fmt.Errorf("project %q no longer exists", msg.OldSlug)
	}
	updated := *existing
	updated.Name = msg.Name
	updated.Path = path
	updated.UpdatedAt = now
	return a.persist(nil, func(reg *project.Registry) error {
		return reg.Update(msg.OldSlug, updated)
	})
}

// persist applies a mutation to a private registry snapshot, writes it, then
// publishes it to the running app. A failed write cannot leak the mutation into
// a later successful save.
func (a *App) persist(lock *config.WriteLock, mutate func(*project.Registry) error) error {
	candidate := *a.registry
	candidate.Projects = append([]project.Project(nil), a.registry.Projects...)
	if err := mutate(&candidate); err != nil {
		return err
	}
	var saveErr error
	if lock == nil {
		saveErr = a.store.Save(&candidate)
	} else {
		saveErr = a.store.SaveLocked(lock, &candidate)
	}
	if saveErr != nil {
		return saveErr
	}
	a.registry = &candidate
	a.dashboard.Refresh(a.registry)
	return nil
}

func (a App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if ended, ok := msg.(msgConnectionEnded); ok {
		a.connectionEnded(ended)
		return a, nil
	}
	switch result := msg.(type) {
	case diffview.MsgDecorated:
		var cmd tea.Cmd
		a.diffView, cmd = a.diffView.Update(result)
		return a, cmd
	case remoteeditor.MsgResult:
		return a.updateRemoteEditor(result)
	case remoteeditor.MsgClosed:
		return a.finishRemoteEditor(result)
	case browser.MsgEditRequested:
		return a.startRemoteEditor(result)
	case msgProjectPrepared:
		return a.applyPreparedProject(result)
	case msgProjectOpened:
		if result.err != nil {
			a.globalError = "Project registry update failed: " + result.err.Error()
			return a, nil
		}
		if a.registry != result.previous {
			store, previous := a.store, a.registry
			return a, func() tea.Msg {
				reg, err := store.Load()
				if err != nil {
					log.Error("reload registry after project open failed", "err", err)
					err = fmt.Errorf("reload registry after project open: %w", err)
				}
				return msgProjectOpened{previous: previous, registry: reg, err: err}
			}
		}
		a.registry = result.registry
		a.dashboard.Refresh(a.registry)
		if p := a.registry.Find(a.currentSlug()); p != nil && p.Path == a.state.WorkingDir {
			pc := *p
			a.state.ActiveProject = &pc
			a.browser.SetProjectName(pc.Name)
		}
		return a, nil
	}
	if cmd := a.loader.Update(msg); cmd != nil {
		return a, cmd
	}
	if a.projectRequest != nil {
		switch input := msg.(type) {
		case tea.KeyMsg:
			if input.String() == "esc" || isActivityCancelKey(input) {
				a.projectRequest = nil
			}
			return a, nil
		case tea.MouseMsg:
			return a, nil
		}
	}

	if a.certPrompt != nil {
		if key, ok := msg.(tea.KeyMsg); ok && key.String() == "ctrl+c" {
			if a.state.Screen == ScreenRemoteEditor {
				a.closeTrustPrompt()
				return a, nil
			}
			return a, tea.Quit
		}
		switch promptMsg := msg.(type) {
		case certtrust.MsgDecision:
			return a.handleCertificateDecision(promptMsg)
		case msgTrustSaved:
			return a.handleTrustSaved(promptMsg)
		case tea.WindowSizeMsg:
			a.certPrompt.SetSize(promptMsg.Width, promptMsg.Height)
		case tea.KeyMsg, tea.MouseMsg:
			if a.trustSaving {
				return a, nil
			}
			var cmd tea.Cmd
			updated, cmd := a.certPrompt.Update(msg)
			a.certPrompt = &updated
			return a, cmd
		}
	}

	if a.hostKeyPrompt != nil {
		if key, ok := msg.(tea.KeyMsg); ok && key.String() == "ctrl+c" {
			if a.state.Screen == ScreenRemoteEditor {
				a.closeTrustPrompt()
				return a, nil
			}
			return a, tea.Quit
		}
		switch promptMsg := msg.(type) {
		case hostkeytrust.MsgDecision:
			return a.handleHostKeyDecision(promptMsg)
		case msgHostKeySaved:
			return a.handleHostKeySaved(promptMsg)
		case tea.WindowSizeMsg:
			a.hostKeyPrompt.SetSize(promptMsg.Width, promptMsg.Height)
		case tea.KeyMsg, tea.MouseMsg:
			if a.trustSaving {
				return a, nil
			}
			updated, cmd := a.hostKeyPrompt.Update(msg)
			a.hostKeyPrompt = &updated
			return a, cmd
		}
	}

	if key, ok := msg.(tea.KeyMsg); ok {
		if a.loader.Active() && isActivityCancelKey(key) {
			a.cancelNetworkActivity()
			return a, nil
		}
		if a.loader.Visible() {
			if key.String() == "esc" {
				a.loader.Hide()
			}
			return a, nil
		}
		if a.loader.Active() && (a.blocksQuitKey(key) || a.blocksNetworkKey(key)) {
			return a, nil
		}
		if a.globalError != "" {
			a.globalError = ""
		}
	}

	if mouse, ok := msg.(tea.MouseMsg); ok {
		// The modal covers the screen underneath, so nothing there is clickable.
		if a.loader.Visible() {
			return a, nil
		}
		// While network work runs, wheel scrolling stays allowed — it only moves
		// the viewport. Buttons could start a second operation, so they don't.
		if a.loader.Active() && !mousepkg.IsWheel(mouse) {
			return a, nil
		}
		if a.globalError != "" {
			a.globalError = ""
		}
	}

	if a.state.Screen == ScreenRemoteEditor {
		switch msg.(type) {
		case tea.WindowSizeMsg, browser.MsgLocalLoaded, browser.MsgPreviewLoaded, browser.MsgPreviewImageShown, diffview.MsgImagesPlaced, browser.MsgRemoteLoaded,
			diffview.MsgDiffLoaded, diffview.MsgDiffError:
		default:
			return a.updateRemoteEditor(msg)
		}
	}

	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		a.state.TermWidth = msg.Width
		a.state.TermHeight = msg.Height
		browserCmd := a.browser.SetSize(msg.Width, msg.Height)
		a.hostManager.SetSize(msg.Width, msg.Height)
		a.hostForm.SetSize(msg.Width, msg.Height)
		a.hostSel.Width = msg.Width
		a.hostSel.Height = msg.Height
		diffCmd := a.diffView.SetSize(msg.Width, msg.Height)
		a.remoteEditor.SetSize(msg.Width, msg.Height)
		a.dashboard.SetSize(msg.Width, msg.Height)
		a.projectForm.SetSize(msg.Width, msg.Height)
		a.projectSel.SetSize(msg.Width, msg.Height)
		return a, tea.Batch(browserCmd, diffCmd)

	case dashboard.MsgProjectChosen:
		cmd := a.openProject(msg.Project)
		return a, cmd

	case dashboard.MsgOpenProjectForm:
		if msg.Project != nil {
			a.projectForm = projectform.NewEdit(*msg.Project, a.state.TermWidth, a.state.TermHeight)
		} else {
			// Pre-fill a new project with the repository the user is in,
			// falling back to the working directory itself.
			suggested := project.SuggestRoot(a.state.WorkingDir)
			a.projectForm = projectform.New(
				filepath.Base(suggested), suggested,
				a.state.TermWidth, a.state.TermHeight)
		}
		a.state.Screen = ScreenProjectForm
		return a, nil

	case dashboard.MsgDeleteProject:
		if err := config.RemoveProjectStore(msg.Slug, func(lock *config.WriteLock) error {
			return a.persist(lock, func(reg *project.Registry) error { return reg.Remove(msg.Slug) })
		}); err != nil {
			a.dashboard.SetStatus("Delete failed: " + err.Error())
			a.state.Screen = ScreenDashboard
			return a, nil
		}

		var closeRemote tea.Cmd
		if a.state.ActiveProject != nil && a.state.ActiveProject.Slug == msg.Slug {
			closeRemote = a.browser.ClearRemote()
			a.state.ActiveProject = nil
			a.state.SelectedHost = nil
			a.browser.SetProjectName("")
			cfg, loadErr := config.Load(a.state.WorkingDir, "")
			if loadErr != nil {
				cfg = &config.MergedConfig{
					GlobalDefaults: a.state.Config.GlobalDefaults,
					UI:             a.state.Config.UI,
					Editor:         a.state.Config.Editor,
					GlobalHosts:    append([]config.Host(nil), a.state.Config.GlobalHosts...),
					Hosts:          make(map[string]config.Host, len(a.state.Config.GlobalHosts)),
					ProjectRoot:    a.state.WorkingDir,
				}
				for _, host := range cfg.GlobalHosts {
					cfg.Hosts[host.Name] = host
				}
			}
			a.state.Config = cfg
			a.hostManager = hostmanager.New(cfg, a.state.TermWidth, a.state.TermHeight)
			a.hostManager.SetTrustManager(a.trust)
			a.browser.SetConfig(cfg)
			if loadErr != nil {
				a.dashboard.SetStatus("Project removed, but global config reload failed: " + loadErr.Error())
			}
		}
		a.state.Screen = ScreenDashboard
		return a, closeRemote

	case dashboard.MsgArchiveProject:
		if p := a.registry.Find(msg.Slug); p != nil {
			updated := *p
			updated.Archived = !updated.Archived
			updated.UpdatedAt = time.Now().UTC()
			if err := a.persist(nil, func(reg *project.Registry) error { return reg.Update(msg.Slug, updated) }); err != nil {
				a.dashboard.SetStatus("Archive failed: " + err.Error())
			}
		}
		a.state.Screen = ScreenDashboard
		return a, nil

	case dashboard.MsgDashboardQuit:
		return a, tea.Quit

	case dashboard.MsgDashboardBack:
		a.state.Screen = ScreenBrowser
		return a, nil

	case projectform.MsgProjectSaved:
		if err := a.saveProjectForm(msg); err != nil {
			a.projectForm.SetErr("Save failed: " + err.Error())
			a.state.Screen = ScreenProjectForm
			return a, nil
		}
		a.state.Screen = ScreenDashboard
		if msg.OldSlug != "" && msg.OldSlug == a.currentSlug() {
			if saved := a.registry.Find(msg.OldSlug); saved != nil {
				if saved.Path != a.state.WorkingDir {
					return a, a.openProject(*saved)
				}
				pc := *saved
				a.state.ActiveProject = &pc
				a.browser.SetProjectName(pc.Name)
			}
		}
		return a, nil

	case projectform.MsgProjectFormCancelled:
		a.state.Screen = ScreenDashboard
		return a, nil

	case browser.MsgOpenDashboard:
		if err := a.openPicker(); err != nil {
			a.browser.SetStatus("Cannot load projects: " + err.Error())
		}
		return a, nil

	case projectselector.MsgSelectorCancelled:
		a.state.Screen = ScreenBrowser
		return a, nil

	case projectselector.MsgOpenDashboard:
		if err := a.reloadRegistry(); err != nil {
			a.projectSel.SetStatus("Cannot load projects: " + err.Error())
			return a, nil
		}
		a.openDashboard(true)
		return a, nil

	case projectselector.MsgProjectChosen:
		if a.state.ActiveProject != nil && a.state.ActiveProject.Slug == msg.Project.Slug && a.state.WorkingDir == msg.Project.Path {
			a.state.Screen = ScreenBrowser
			return a, nil
		}
		cmd := a.openProject(msg.Project)
		return a, cmd

	case browser.MsgSyncRequested:
		a.pendingDiffStatus = ""
		a.pendingDiffErrors = nil
		a.state.Selection = msg.Selection
		a.state.RemoteSelection = msg.RemoteSelection
		a.state.ScopeOptions = msg.Options
		if msg.Host != nil {
			h := *msg.Host
			tracker := progress.NewTracker("Connecting…")
			return a, tea.Batch(
				diffview.LoadCmd(a.beginDiffRequest(), a.loadRequest(h, msg.Conn, nil), tracker),
				a.startNetworkActivity(activityDiffLoad, "Loading diffs…", tracker),
			)
		}
		a.state.HostSelectorPurpose = HostSelectorForSync
		a.hostSel = hostselector.New(a.state.Config, a.state.TermWidth, a.state.TermHeight)
		a.state.Screen = ScreenHostSelector
		return a, nil

	case browser.MsgBrowseRemoteRequested:
		a.state.HostSelectorPurpose = HostSelectorForRemoteBrowse
		a.hostSel = hostselector.New(a.state.Config, a.state.TermWidth, a.state.TermHeight)
		a.state.Screen = ScreenHostSelector
		return a, nil

	case hostselector.MsgHostChosen:
		h := msg.Host
		a.state.Screen = ScreenBrowser
		if a.state.HostSelectorPurpose == HostSelectorForRemoteBrowse {
			cmd := a.browser.StartRemote(h)
			_, tracker, _ := a.browser.LoadingActivity()
			return a, tea.Batch(cmd, a.startNetworkActivity(activityRemoteLoad, "Connecting to "+h.Name+"…", tracker))
		}
		tracker := progress.NewTracker("Connecting…")
		return a, tea.Batch(
			diffview.LoadCmd(a.beginDiffRequest(), a.loadRequest(h, nil, nil), tracker),
			a.startNetworkActivity(activityDiffLoad, "Loading diffs…", tracker),
		)

	case hostselector.MsgSelectorCancelled:
		a.state.Screen = ScreenBrowser
		return a, nil

	case browser.MsgRemoteLoaded:
		accepted := a.browser.AcceptsRemoteResult(msg)
		if !accepted && msg.Conn != nil && (msg.Conn == a.browser.Connection() || msg.Conn == a.remoteEditor.Connection() || msg.Conn == a.diffView.Connection()) {
			return a, nil
		}
		var cmd tea.Cmd
		a.browser, cmd = a.browser.Update(msg)
		if !accepted {
			return a, cmd
		}
		if msg.Err == nil && msg.Conn != nil {
			cmd = tea.Batch(cmd, a.watchConnection(msg.Conn))
		}
		a.finishNetworkActivity(activityRemoteLoad)
		if msg.Err != nil && a.openTrustPrompt(trustOperationRemoteBrowse, msg.Host, msg.Err) {
			return a, cmd
		}
		if msg.Err != nil && !progress.IsCanceled(msg.Err) {
			a.globalError = msg.Err.Error()
		}
		return a, cmd

	case browser.MsgPreviewLoaded:
		accepted := a.browser.AcceptsPreviewResult(msg)
		var cmd tea.Cmd
		a.browser, cmd = a.browser.Update(msg)
		if accepted && msg.Remote() && msg.Failure() != nil {
			if host, ok := msg.Host(); ok && a.openTrustPrompt(trustOperationRemoteBrowse, host, msg.Failure()) {
				return a, cmd
			}
		}
		return a, cmd

	case browser.MsgLocalLoaded, browser.MsgPreviewImageShown:
		var cmd tea.Cmd
		a.browser, cmd = a.browser.Update(msg)
		return a, cmd

	case diffview.MsgImagesPlaced:
		var cmd tea.Cmd
		a.diffView, cmd = a.diffView.Update(msg)
		return a, cmd

	case browser.MsgRemoteChildrenLoaded:
		if a.state.Screen != ScreenBrowser {
			return a, nil
		}
		accepted := a.browser.AcceptsRemoteChildrenResult(msg)
		var cmd tea.Cmd
		a.browser, cmd = a.browser.Update(msg)
		if accepted && msg.Err != nil && a.openTrustPrompt(trustOperationRemoteBrowse, msg.Host, msg.Err) {
			return a, cmd
		}
		return a, cmd

	case diffview.MsgDiffLoaded:
		if !a.acceptsDiffResult(msg.RequestID) {
			log.Info("discarding abandoned diff result", "host", msg.Host.Name, "request", msg.RequestID)
			return a, func() tea.Msg {
				if msg.Conn != nil {
					if err := msg.Conn.Close(); err != nil {
						log.Error("close abandoned diff connection", "err", err)
					}
				}
				if msg.Root != nil {
					if err := msg.Root.Close(); err != nil {
						log.Error("close abandoned diff root", "err", err)
					}
				}
				return nil
			}
		}
		a.diffRequest = 0
		a.finishNetworkActivity(activityDiffLoad)
		// The host comes from the result, never from app state: sessions,
		// connection and host must belong to the same request.
		host := msg.Host
		a.state.SelectedHost = &host
		a.diffView = diffview.New(
			msg.Sessions,
			host,
			msg.Conn, // connection stays open for sync ops
			msg.Root, // project root stays open for local sync ops
			a.state.TermWidth,
			a.state.TermHeight,
		)
		if a.state.ActiveProject != nil {
			a.diffView.SetProjectName(a.state.ActiveProject.Name)
		}
		if a.state.Config != nil && a.state.Config.UI.Diff != nil {
			a.diffView.SetPreferences(*a.state.Config.UI.Diff)
		}
		a.diffView.SetScope(msg.Scope, msg.Options)
		a.diffView.SetImages(a.images)
		if a.pendingDiffView != nil && a.pendingDiffViewID == msg.RequestID {
			a.diffView.RestoreView(*a.pendingDiffView)
		}
		a.pendingDiffView, a.pendingDiffViewID = nil, 0
		if a.pendingDiffStatus != "" || len(a.pendingDiffErrors) > 0 {
			a.diffView.SetSyncResult(a.pendingDiffStatus, a.pendingDiffErrors)
			a.pendingDiffStatus = ""
			a.pendingDiffErrors = nil
		}
		failed := 0
		for _, session := range msg.Sessions {
			if session.Err != nil {
				failed++
			}
		}
		if failed > 0 {
			a.globalError = fmt.Sprintf("Comparison failed for %d file(s)", failed)
		}
		a.state.Screen = ScreenDiffView
		return a, tea.Batch(a.watchConnection(msg.Conn), a.diffView.Init())

	case diffview.MsgDiffError:
		log.Error("diff load failed", "host", msg.Host.Name, "err", msg.Err)
		if !a.acceptsDiffResult(msg.RequestID) {
			return a, nil
		}
		a.diffRequest = 0
		a.finishNetworkActivity(activityDiffLoad)
		if a.openTrustPrompt(trustOperationDiffLoad, msg.Host, msg.Err) {
			return a, nil
		}
		a.pendingDiffView, a.pendingDiffViewID = nil, 0
		if !progress.IsCanceled(msg.Err) {
			a.globalError = "Diff comparison failed: " + msg.Err.Error()
		}
		a.pendingDiffStatus = ""
		a.pendingDiffErrors = nil
		return a, nil

	case diffview.MsgScopeReloadRequested:
		if a.state.Screen != ScreenDiffView || a.state.SelectedHost == nil {
			return a, nil
		}
		a.state.ScopeOptions.IncludeIgnored = msg.IncludeIgnored
		// Verification applies to the one comparison that asks for it.
		a.state.ScopeOptions.Verify = msg.Verify
		a.pendingDiffStatus = msg.Status
		a.pendingDiffErrors = append([]internalsync.Failure(nil), msg.Errors...)
		if a.state.Selection != nil {
			for _, path := range msg.DeletedLocal {
				delete(a.state.Selection.Marked, path)
				if a.browser.Selection != nil {
					delete(a.browser.Selection.Marked, path)
				}
			}
		}
		if a.state.RemoteSelection != nil {
			for _, path := range msg.DeletedRemote {
				delete(a.state.RemoteSelection.Marked, path)
				if a.browser.RemoteSelection != nil {
					delete(a.browser.RemoteSelection.Marked, path)
				}
			}
		}
		host := *a.state.SelectedHost
		view := a.diffView.SnapshotView()
		// The comparison takes over an open connection instead of logging in
		// again; without one it connects itself.
		conn, closeDiff := a.diffView.Release()
		a.watchConnection(nil)
		a.state.Screen = ScreenBrowser
		tracker := progress.NewTracker("Connecting…")
		requestID := a.beginDiffRequest()
		a.pendingDiffView, a.pendingDiffViewID = &view, requestID
		load := diffview.LoadCmd(requestID, a.loadRequest(host, conn, nil), tracker)
		return a, tea.Sequence(closeDiff, tea.Batch(load,
			a.startNetworkActivity(activityDiffLoad, "Rebuilding sync scope…", tracker)))

	case diffview.MsgBackToBrowser:
		a.watchConnection(nil)
		closeDiff := a.diffView.Close()
		a.state.Screen = ScreenBrowser
		if a.state.Selection != nil {
			a.state.Selection.Clear()
		}
		if a.state.RemoteSelection != nil {
			a.state.RemoteSelection.Clear()
		}
		if a.browser.Selection != nil {
			a.browser.Selection.Clear()
		}
		if a.browser.RemoteSelection != nil {
			a.browser.RemoteSelection.Clear()
		}
		a.state.Selection = a.browser.Selection
		a.state.RemoteSelection = a.browser.RemoteSelection
		refreshLocal := a.browser.RefreshLocal()
		if a.state.SelectedHost != nil {
			h := *a.state.SelectedHost
			cmd := a.browser.StartRemote(h)
			_, tracker, _ := a.browser.LoadingActivity()
			return a, tea.Batch(closeDiff, refreshLocal, cmd, a.startNetworkActivity(activityRemoteLoad, "Connecting to "+h.Name+"…", tracker))
		}
		return a, tea.Batch(closeDiff, refreshLocal)

	case browser.MsgOpenHostManager:
		a.hostManager = hostmanager.New(a.state.Config, a.state.TermWidth, a.state.TermHeight)
		a.hostManager.SetTrustManager(a.trust)
		a.state.Screen = ScreenHostManager
		return a, nil

	case hostmanager.MsgBackToBrowser:
		a.state.Screen = ScreenBrowser
		return a, nil

	case hostmanager.MsgTrustReset:
		var closeCmd tea.Cmd
		if msg.Err == nil {
			closeCmd = a.closeConnectionsFor(msg.Host)
		}
		var cmd tea.Cmd
		a.hostManager, cmd = a.hostManager.Update(msg)
		return a, tea.Batch(closeCmd, cmd)

	case hostmanager.MsgTestResult:
		accepted := a.hostManager.AcceptsTestResult(msg.ID)
		var cmd tea.Cmd
		a.hostManager, cmd = a.hostManager.Update(msg)
		if !accepted {
			return a, cmd
		}
		a.finishNetworkActivity(activityHostTest)
		if msg.Err != nil && a.openTrustPrompt(trustOperationHostTest, msg.Host, msg.Err) {
			return a, cmd
		}
		if msg.Err != nil && !progress.IsCanceled(msg.Err) {
			a.globalError = "Connection test failed: " + msg.Err.Error()
		}
		return a, cmd

	case hostmanager.MsgOpenForm:
		if msg.Host != nil && msg.Duplicate {
			a.hostForm = hostform.NewDuplicate(*msg.Host, msg.Scope,
				a.state.Config.ProjectSlug, a.state.TermWidth, a.state.TermHeight)
		} else if msg.Host != nil {
			a.hostForm = hostform.NewEdit(*msg.Host, msg.Scope,
				a.state.Config.ProjectSlug, a.state.TermWidth, a.state.TermHeight)
		} else {
			a.hostForm = hostform.New(msg.Scope,
				a.state.Config.ProjectSlug, a.state.TermWidth, a.state.TermHeight)
		}
		a.state.Screen = ScreenHostForm
		return a, nil

	case hostmanager.MsgDeleteHost:
		var err error
		if msg.Scope == config.ScopeGlobal {
			err = config.DeleteGlobalHost(a.state.Config, msg.Name)
		} else {
			err = config.DeleteProjectHost(a.state.Config, msg.Name)
		}
		a.hostManager.Refresh()
		if err != nil {
			log.Error("delete host failed", "host", msg.Name, "err", err)
			a.hostManager.SetErr("Delete failed: " + a.describeConfigError(err))
		}
		a.state.Screen = ScreenHostManager
		if err != nil {
			return a, nil
		}
		return a, a.reconcileRemoteHost()

	case hostmanager.MsgLinkPickerRequested:
		targets, err := config.LinkTargets(a.state.Config)
		if err != nil {
			log.Error("list link targets failed", "err", err)
			a.hostManager.SetErr("Cannot list servers: " + err.Error())
			return a, nil
		}
		a.hostManager.OpenPicker(targets, a.projectNames())
		return a, nil

	case hostmanager.MsgLinkTargetChosen:
		server, err := a.linkServer(msg.Target)
		if server.Name == "" {
			a.hostManager.SetErr("Link failed: " + err.Error())
			return a, nil
		}
		source := msg.Target.Host
		a.hostForm = hostform.NewLink(server, a.freeProjectHostName(source.Name), source.RootPath,
			a.state.Config.ProjectSlug, a.state.TermWidth, a.state.TermHeight)
		if err != nil {
			a.hostForm.SetErr(err.Error())
		}
		a.hostManager.Refresh()
		a.state.Screen = ScreenHostForm
		return a, nil

	case hostform.MsgLinkChosen:
		server, err := a.linkServer(msg.Target)
		if server.Name == "" {
			a.hostForm.SetErr("Link failed: " + err.Error())
			return a, nil
		}
		link := config.Resolve(config.Host{Name: msg.Host.Name, RootPath: msg.Host.RootPath, Mappings: msg.Host.Mappings}, server)
		if saveErr := config.SaveProjectHost(a.state.Config, link, msg.OldName); saveErr != nil {
			a.hostForm.SetErr("Save failed: " + saveErr.Error())
			a.hostManager.Refresh()
			return a, nil
		}
		a.hostManager.Refresh()
		if err != nil {
			a.hostManager.SetErr(err.Error())
		}
		a.state.Screen = ScreenHostManager
		return a, a.reconcileRemoteHost()

	case hostform.MsgHostSaved:
		if msg.Scope == config.ScopeProject && !msg.Host.IsLink() && !msg.KeepConnection {
			if target, ok := a.sameEndpoint(msg.Host); ok {
				a.hostForm.OfferLink(target, a.describeTarget(target))
				return a, nil
			}
		}
		var err error
		if msg.Scope == config.ScopeGlobal {
			err = config.SaveGlobalHost(a.state.Config, msg.Host, msg.OldName)
		} else {
			err = config.SaveProjectHost(a.state.Config, msg.Host, msg.OldName)
		}
		if err != nil {
			a.hostForm.SetErr("Save failed: " + a.describeConfigError(err))
			a.state.Screen = ScreenHostForm
			return a, nil
		}
		a.hostManager.Refresh()
		a.state.Screen = ScreenHostManager
		return a, a.reconcileRemoteHost()

	case hostform.MsgFormCancelled:
		a.state.Screen = ScreenHostManager
		return a, nil
	}

	switch a.state.Screen {
	case ScreenRegisterPrompt:
		key, ok := msg.(tea.KeyMsg)
		if !ok {
			return a, nil
		}
		switch key.String() {
		case "y", "Y", "enter":
			if err := a.registerPending(); err != nil {
				a.browser.SetStatus("Register failed: " + err.Error())
			} else {
				a.browser.SetStatus("Registered project: " + a.state.PendingRegisterName)
				a.adoptRegisteredProject()
			}
		}
		// any other key dismisses without registering
		a.state.Screen = ScreenBrowser
		return a, nil
	case ScreenDashboard:
		var cmd tea.Cmd
		a.dashboard, cmd = a.dashboard.Update(msg)
		return a, cmd
	case ScreenProjectForm:
		var cmd tea.Cmd
		a.projectForm, cmd = a.projectForm.Update(msg)
		return a, cmd
	case ScreenProjectSelector:
		var cmd tea.Cmd
		a.projectSel, cmd = a.projectSel.Update(msg)
		return a, cmd
	case ScreenBrowser:
		_, _, wasLoading := a.browser.LoadingActivity()
		var cmd tea.Cmd
		a.browser, cmd = a.browser.Update(msg)
		label, tracker, isLoading := a.browser.LoadingActivity()
		if !wasLoading && isLoading && !a.loader.Active() {
			return a, tea.Batch(cmd, a.startNetworkActivity(activityRemoteLoad, label, tracker))
		}
		return a, cmd
	case ScreenHostSelector:
		var cmd tea.Cmd
		a.hostSel, cmd = a.hostSel.Update(msg)
		return a, cmd
	case ScreenHostManager:
		_, _, wasTesting := a.hostManager.Testing()
		var cmd tea.Cmd
		a.hostManager, cmd = a.hostManager.Update(msg)
		target, tracker, isTesting := a.hostManager.Testing()
		if !wasTesting && isTesting && !a.loader.Active() {
			return a, tea.Batch(cmd, a.startNetworkActivity(activityHostTest, "Testing "+target+"…", tracker))
		}
		return a, cmd
	case ScreenHostForm:
		var cmd tea.Cmd
		a.hostForm, cmd = a.hostForm.Update(msg)
		return a, cmd
	case ScreenDiffView:
		_, _, wasLoading := a.diffView.LoadingActivity()
		var cmd tea.Cmd
		a.diffView, cmd = a.diffView.Update(msg)
		label, tracker, isLoading := a.diffView.LoadingActivity()
		if !wasLoading && isLoading && !a.loader.Active() {
			return a, tea.Batch(cmd, a.startNetworkActivity(activityDiffView, label, tracker))
		}
		if wasLoading && !isLoading {
			a.finishNetworkActivity(activityDiffView)
		}
		switch result := msg.(type) {
		case diffview.MsgSyncError:
			if closeCmd, opened := a.openDiffCertificatePrompt(result.Err); opened {
				return a, tea.Batch(closeCmd, cmd)
			}
			if !progress.IsCanceled(result.Err) {
				a.globalError = result.Err.Error()
			}
		case diffview.MsgSynced:
			if result.Conn != nil && result.Conn == a.diffView.Connection() {
				cmd = tea.Batch(cmd, a.browser.RefreshLocal())
			}
		case diffview.MsgBulkSyncDone:
			if result.Conn != nil && result.Conn == a.diffView.Connection() {
				for _, selection := range []*fs.SelectionState{a.state.Selection, a.browser.Selection} {
					if selection != nil {
						for _, path := range result.DeletedLocal {
							delete(selection.Marked, path)
						}
					}
				}
				for _, selection := range []*fs.SelectionState{a.state.RemoteSelection, a.browser.RemoteSelection} {
					if selection != nil {
						for _, path := range result.DeletedRemote {
							delete(selection.Marked, path)
						}
					}
				}
				if result.Done > 0 {
					cmd = tea.Batch(cmd, a.browser.RefreshLocal())
				}
			}
			for _, failure := range result.Errors {
				if closeCmd, opened := a.openDiffCertificatePrompt(failure.Err); opened {
					return a, tea.Batch(closeCmd, cmd)
				}
			}
		}
		return a, cmd
	}

	return a, nil
}

func (a App) baseView() string {
	switch a.state.Screen {
	case ScreenRegisterPrompt:
		box := lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(styles.ColorDir).
			Padding(1, 2)
		content := styles.Header.Render("Register this project?") + "\n\n" +
			styles.File.Render(styles.SafeText(a.state.PendingRegisterName)) + "  " +
			styles.Muted.Render(styles.SafeText(a.state.PendingRegisterPath)) + "\n\n" +
			styles.Dir.Render("[y]") + styles.Muted.Render(" register   ") +
			styles.Dir.Render("[n]") + styles.Muted.Render(" skip")
		return lipgloss.Place(
			a.state.TermWidth, a.state.TermHeight,
			lipgloss.Center, lipgloss.Center,
			box.Render(content),
		)
	case ScreenDashboard:
		return a.dashboard.View()
	case ScreenProjectForm:
		return a.projectForm.View()
	case ScreenProjectSelector:
		return loading.OverlayCentered(
			a.browser.View(),
			a.projectSel.View(),
			a.state.TermWidth,
			a.state.TermHeight,
		)
	case ScreenBrowser:
		return a.browser.View()
	case ScreenHostSelector:
		return lipgloss.Place(
			a.state.TermWidth,
			a.state.TermHeight,
			lipgloss.Center,
			lipgloss.Center,
			a.hostSel.View(),
		)
	case ScreenDiffView:
		return a.diffView.View()
	case ScreenRemoteEditor:
		return a.remoteEditor.View()
	case ScreenHostManager:
		return a.hostManager.View()
	case ScreenHostForm:
		return a.hostForm.View()
	default:
		return ""
	}
}

// View renders the active screen and then applies global activity/error UI.
func (a App) View() string {
	base := a.baseView()
	if a.certPrompt != nil {
		return a.certPrompt.Overlay(base)
	}
	if a.hostKeyPrompt != nil {
		return a.hostKeyPrompt.Overlay(base)
	}
	if a.loader.Visible() {
		return a.loader.Overlay(base, a.state.TermWidth, a.state.TermHeight)
	}
	if a.projectRequest != nil {
		return replaceStatusLine(base, a.state.TermWidth, a.state.TermHeight,
			"Opening "+a.projectRequest.project.Name+"…  [Esc/q] cancel", false)
	}
	if a.loader.BackgroundVisible() {
		return replaceStatusLine(base, a.state.TermWidth, a.state.TermHeight,
			"⏳ "+a.loader.Status()+" — running in background  [q] cancel", false)
	}
	if a.globalError != "" {
		return replaceStatusLine(base, a.state.TermWidth, a.state.TermHeight,
			"Error: "+a.globalError, true)
	}
	return base
}

func replaceStatusLine(view string, width, height int, text string, isError bool) string {
	if height <= 0 {
		return view
	}
	lines := strings.Split(view, "\n")
	for len(lines) < height {
		lines = append(lines, "")
	}
	if len(lines) > height {
		lines = lines[:height]
	}
	line := styles.KeyHints("  "+text, styles.Warn)
	if isError {
		line = styles.Err.Render("  " + styles.SafeText(text))
	}
	if width > 4 && lipgloss.Width(line) > width-2 {
		line = ansi.Truncate(line, width-2, "…")
	}
	line += strings.Repeat(" ", max(0, width-lipgloss.Width(line)))
	lines[height-1] = line
	return strings.Join(lines, "\n")
}
