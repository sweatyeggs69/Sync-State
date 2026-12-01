package syncstate

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

const TaskKey = "sync"

// Runner serves the scheduled task and the settings page's Check
// connection button.
type Runner struct {
	pluginv1.UnimplementedScheduledTaskServer
	pluginv1.UnimplementedConfigurationChecksServer

	Store Store
	HTTP  *http.Client
	// SiloURL and PlexTVURL override the host-reported Silo API address and
	// plex.tv (tests).
	SiloURL   string
	PlexTVURL string
	// Jitter is the most a scheduled run waits before starting, so many
	// installs don't hit remote servers at the same moment.
	Jitter time.Duration
	Now    func() time.Time

	mu      sync.Mutex
	config  []*pluginv1.ConfigEntry
	siloEP  *Silo
	siloKey string

	// The sync runs in the background: Silo gives a plugin's scheduled task
	// only 10 seconds (pluginhost DefaultControlTimeout), far less than a
	// sync takes.
	syncing  bool
	wg       sync.WaitGroup
	last     map[string]any // summary of the last finished sync
	lastFail string         // why the last sync failed, or ""
}

// SyncTimeout bounds one background sync.
const SyncTimeout = 2 * time.Hour

// Configure stores the settings page; the host calls it on start and on
// every save. Validation happens at run and check time.
func (r *Runner) Configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	r.mu.Lock()
	r.config = entries
	r.mu.Unlock()
	return nil
}

// Run starts a sync in the background and returns at once, reporting how
// the previous sync went. A run whose previous sync failed is marked failed,
// so the failure shows in Silo's task history; details go to the Silo
// container's log.
func (r *Runner) Run(_ context.Context, _ *pluginv1.RunScheduledTaskRequest) (*pluginv1.RunScheduledTaskResponse, error) {
	r.mu.Lock()
	if r.syncing {
		r.mu.Unlock()
		return summary(map[string]any{"status": "a sync is already running"}), nil
	}
	r.syncing = true
	entries, last, lastFail := r.config, r.last, r.lastFail
	r.wg.Add(1)
	r.mu.Unlock()

	go r.background(entries)

	out := map[string]any{"status": "sync started"}
	if last != nil {
		out["previous"] = last
	}
	if lastFail != "" {
		return nil, errors.New("previous sync failed: " + lastFail)
	}
	return summary(out), nil
}

func (r *Runner) background(entries []*pluginv1.ConfigEntry) {
	defer r.wg.Done()
	ctx, cancel := context.WithTimeout(context.Background(), SyncTimeout)
	defer cancel()
	if r.Jitter > 0 {
		time.Sleep(rand.N(r.Jitter))
	}
	results, err := r.SyncAll(ctx, entries)
	var failed []string
	if err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			logf("sync-state: cannot sync: %s", line)
		}
		failed = append(failed, err.Error())
	}
	for _, res := range results {
		infof("sync-state: %s: %d watched, %d unwatched, %d resume points, %d not in a library",
			res.Person, res.Watched, res.Unwatched, res.Positions, res.Missing)
		for _, e := range res.Errors {
			logf("sync-state: %s: %s", res.Person, e)
		}
		if len(res.Errors) > 0 {
			failed = append(failed, res.Person+": "+strings.Join(res.Errors, "; "))
		}
	}
	r.mu.Lock()
	r.syncing = false
	r.last = map[string]any{"finished_at": r.now().Format(time.RFC3339), "people": toAny(results)}
	r.lastFail = strings.Join(failed, " | ")
	r.mu.Unlock()
}

// Wait blocks until background syncs finish (tests).
func (r *Runner) Wait() { r.wg.Wait() }

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// setup is a validated configuration with its endpoints and each person's
// bindings.
type setup struct {
	cfg       Config
	endpoints map[string]Endpoint
	people    []boundPerson
}

type boundPerson struct {
	key      string // stable snapshot key: Silo account ID
	name     string
	bindings []Binding
}

func (r *Runner) silo(key string) (*Silo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.siloEP != nil && r.siloKey == key {
		return r.siloEP, nil
	}
	s, err := NewSilo(key, r.SiloURL, r.Store, r.HTTP)
	if err != nil {
		return nil, err
	}
	r.siloEP, r.siloKey = s, key
	return s, nil
}

// prepare validates settings against the live servers. Problems are
// collected so Check connection can list them all at once.
func (r *Runner) prepare(ctx context.Context, entries []*pluginv1.ConfigEntry) (*setup, []string) {
	cfg, err := ParseConfig(entries)
	var problems []string
	if err != nil {
		problems = append(problems, err.Error())
	}
	s := &setup{cfg: cfg, endpoints: map[string]Endpoint{}}
	silo, err := r.silo(cfg.SiloKey)
	if err != nil {
		return nil, append(problems, "Silo: "+err.Error())
	}
	silo.BeginRun()
	s.endpoints["silo"] = silo
	for _, name := range remoteNames {
		rc := cfg.Remote(name)
		if !rc.Enabled {
			continue
		}
		var ep Endpoint
		switch name {
		case "plex":
			var plex *Plex
			if plex, err = NewPlex(rc, r.HTTP); err == nil && r.PlexTVURL != "" {
				plex.plexTV = r.PlexTVURL
			}
			ep = plex
		case "jellyfin":
			ep, err = NewJellyfin(rc, r.HTTP)
		case "emby":
			ep, err = NewEmby(rc, r.HTTP)
		}
		if err != nil {
			problems = append(problems, title(name)+": "+err.Error())
			continue
		}
		s.endpoints[name] = ep
	}
	if len(s.endpoints) < 2 {
		problems = append(problems, "Turn on at least one of Plex, Jellyfin or Emby")
	}

	accounts := map[string][]Account{}
	for name, ep := range s.endpoints {
		list, err := ep.Accounts(ctx)
		if err != nil {
			problems = append(problems, title(name)+": "+err.Error())
			continue
		}
		accounts[name] = list
	}
	for _, person := range cfg.People {
		siloAccount, ok := findAccount(accounts["silo"], person.Silo)
		if !ok {
			if accounts["silo"] != nil {
				problems = append(problems, fmt.Sprintf("People line %d: no Silo profile %q. Silo profiles: %s", person.Line, person.Silo, names(accounts["silo"])))
			}
			continue
		}
		bp := boundPerson{key: siloAccount.ID, name: siloAccount.Name, bindings: []Binding{{Endpoint: s.endpoints["silo"], Account: siloAccount}}}
		for _, name := range remoteNames {
			wanted, listed := person.Remotes[name]
			if !listed {
				continue
			}
			ep, on := s.endpoints[name]
			if !on {
				problems = append(problems, fmt.Sprintf("People line %d: %s is not turned on", person.Line, title(name)))
				continue
			}
			if accounts[name] == nil {
				continue // reported above
			}
			account, ok := findAccount(accounts[name], wanted)
			if !ok {
				problems = append(problems, fmt.Sprintf("People line %d: no %s user %q. %s users: %s", person.Line, title(name), wanted, title(name), names(accounts[name])))
				continue
			}
			bp.bindings = append(bp.bindings, Binding{Endpoint: ep, Account: account})
		}
		if len(bp.bindings) > 1 {
			s.people = append(s.people, bp)
		}
	}
	if len(cfg.People) == 0 && accounts["silo"] != nil {
		problems = append(problems, "Add at least one line under People, e.g.  "+exampleLine(accounts))
	}
	if cfg.FirstSync != FirstSyncMerge {
		if _, ok := s.endpoints[cfg.FirstSync]; !ok {
			problems = append(problems, "First sync source "+title(cfg.FirstSync)+" is not turned on")
		}
	}
	return s, problems
}

// SyncAll runs every mapped person. Settings problems stop the run before
// anything is written.
func (r *Runner) SyncAll(ctx context.Context, entries []*pluginv1.ConfigEntry) ([]PersonResult, error) {
	s, problems := r.prepare(ctx, entries)
	if len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	for _, ep := range s.endpoints {
		if b, ok := ep.(interface{ BeginRun() }); ok {
			b.BeginRun()
		}
	}
	engine := &Engine{Store: r.Store, Now: r.Now}
	var results []PersonResult
	for _, person := range s.people {
		res := engine.SyncPerson(ctx, person.key, person.bindings, s.cfg.FirstSync, s.cfg.Positions)
		res.Person = person.name
		results = append(results, res)
	}
	return results, nil
}

// TestConfiguration checks staged settings for the Check connection button,
// then dry-runs the sync's reads so problems show on the settings page:
// Silo shows only "Task failed" for a failed run, and plugin output never
// reaches its Server Log. Nothing is written.
func (r *Runner) TestConfiguration(ctx context.Context, req *pluginv1.TestConfigurationRequest) (*pluginv1.TestConfigurationResponse, error) {
	s, problems := r.prepare(ctx, req.GetConfig())
	if len(problems) == 0 {
		problems = r.dryRun(ctx, s)
	}
	if len(problems) > 0 {
		return &pluginv1.TestConfigurationResponse{Ok: false, Message: strings.Join(problems, "\n")}, nil
	}
	return &pluginv1.TestConfigurationResponse{Ok: true}, nil
}

func (r *Runner) dryRun(ctx context.Context, s *setup) []string {
	var problems []string
	for _, ep := range s.endpoints {
		if b, ok := ep.(interface{ BeginRun() }); ok {
			b.BeginRun()
		}
	}
	silo, _ := s.endpoints["silo"].(*Silo)
	if silo != nil {
		if err := silo.probeCatalog(ctx); err != nil {
			problems = append(problems, "Silo catalog lookup: "+err.Error())
		}
	}
	for _, person := range s.people {
		for _, b := range person.bindings {
			name := b.Endpoint.Name()
			if name == "silo" && silo != nil {
				// Reading Silo needs the person's Sync State key, which the
				// first sync creates; a check doesn't create keys.
				userID, _ := splitAccount(b.Account)
				if !silo.hasKey(ctx, userID) {
					continue
				}
			}
			if _, err := b.Endpoint.Read(ctx, b.Account); err != nil {
				problems = append(problems, fmt.Sprintf("Reading %s's %s history: %v", person.name, title(name), err))
			}
		}
	}
	return problems
}

// findAccount matches a name from the People setting, ignoring case and
// accepting aliases such as an email address or "user › profile".
func findAccount(accounts []Account, name string) (Account, bool) {
	want := strings.ToLower(normalizeProfileName(name))
	for _, a := range accounts {
		if strings.ToLower(normalizeProfileName(a.Name)) == want {
			return a, true
		}
	}
	for _, a := range accounts {
		for _, alias := range a.Aliases {
			if alias != "" && strings.ToLower(normalizeProfileName(alias)) == want {
				return a, true
			}
		}
	}
	return Account{}, false
}

func names(accounts []Account) string {
	list := make([]string, 0, len(accounts))
	for _, a := range accounts {
		list = append(list, a.Name)
	}
	sort.Strings(list)
	if len(list) == 0 {
		return "(none)"
	}
	return strings.Join(list, ", ")
}

func exampleLine(accounts map[string][]Account) string {
	line := "kyle"
	if silo := accounts["silo"]; len(silo) > 0 {
		line = silo[0].Name
	}
	line += " ="
	sep := " "
	for _, name := range remoteNames {
		if list := accounts[name]; len(list) > 0 {
			line += sep + name + ":" + list[0].Name
			sep = ", "
		}
	}
	return line
}

func title(name string) string {
	switch name {
	case "plex":
		return "Plex"
	case "jellyfin":
		return "Jellyfin"
	case "emby":
		return "Emby"
	case "silo":
		return "Silo"
	}
	return name
}

// logf writes to stderr. Silo's plugin host (hashicorp go-plugin) copies
// lines tagged with a level into the Silo container's console log; untagged
// lines are dropped as debug output. Silo's Server Log page doesn't show
// plugin output.
var logf = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[ERROR] "+format+"\n", args...)
}

var infof = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[INFO] "+format+"\n", args...)
}

func summary(values map[string]any) *pluginv1.RunScheduledTaskResponse {
	out, _ := structpb.NewStruct(values)
	return &pluginv1.RunScheduledTaskResponse{Output: out}
}

func toAny(results []PersonResult) []any {
	out := make([]any, 0, len(results))
	for _, r := range results {
		out = append(out, map[string]any{
			"person": r.Person, "watched": r.Watched, "unwatched": r.Unwatched,
			"positions": r.Positions, "not_in_library": r.Missing,
		})
	}
	return out
}
