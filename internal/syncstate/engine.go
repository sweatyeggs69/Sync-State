package syncstate

import (
	"context"
	"fmt"
	"sort"
	"time"
)

// positionThreshold is how far a resume point must move to count as a
// change, so small clock and rounding differences don't bounce around.
const positionThreshold = 30 * time.Second

// Binding is one person's account on one endpoint.
type Binding struct {
	Endpoint Endpoint
	Account  Account
}

// PersonResult summarizes one person's run.
type PersonResult struct {
	Person    string   `json:"person"`
	Watched   int      `json:"watched"`
	Unwatched int      `json:"unwatched"`
	Positions int      `json:"positions"`
	Missing   int      `json:"missing"`
	Errors    []string `json:"errors,omitempty"`
}

type changeKind int

const (
	changeWatched changeKind = iota + 1
	changeUnwatched
	changePosition
)

type change struct {
	kind     changeKind
	at       time.Time
	source   string // endpoint name
	ref      string // source endpoint's ref
	title    Title
	position time.Duration
	duration time.Duration
}

// Engine runs one person at a time. Endpoints hold their own caches.
type Engine struct {
	Store Store
	Now   func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

// SyncPerson brings every bound endpoint into line for one person.
// firstSync is FirstSyncMerge or an endpoint name that wins the first run.
func (e *Engine) SyncPerson(ctx context.Context, person string, bindings []Binding, firstSync string, positions bool) PersonResult {
	result := PersonResult{Person: person}
	fail := func(format string, args ...any) PersonResult {
		result.Errors = append(result.Errors, fmt.Sprintf(format, args...))
		return result
	}
	now := e.now()
	prev, err := loadSnapshot(ctx, e.Store, person)
	if err != nil {
		// An unreadable snapshot is treated as a first run in merge mode,
		// which only adds state and so can't erase anything.
		result.Errors = append(result.Errors, "previous sync state unreadable, merging: "+err.Error())
		prev, firstSync = nil, FirstSyncMerge
	}

	// Read every endpoint. One failure stops this person: diffing against
	// a partial read would look like unwatches.
	cur := map[string]map[string]Record{}
	for _, b := range bindings {
		records, err := b.Endpoint.Read(ctx, b.Account)
		if err != nil {
			return fail("%s: %v", b.Endpoint.Name(), err)
		}
		byRef := map[string]Record{}
		for _, r := range records {
			if !positions {
				r.Position, r.PositionAt = 0, time.Time{}
				if !r.Watched {
					continue
				}
			}
			byRef[r.Ref] = r
		}
		cur[b.Endpoint.Name()] = byRef
	}

	// Group the same title across endpoints: by external IDs first, then by
	// file name where the IDs don't contradict.
	var all []Title
	for _, recs := range cur {
		for _, r := range recs {
			all = append(all, r.Title)
		}
	}
	if prev != nil {
		for _, recs := range prev.Endpoints {
			for _, r := range recs {
				all = append(all, r.Title)
			}
		}
	}
	groups := groupTitles(all)

	changes := e.detect(prev, cur, bindings, firstSync, now)

	// The winning change per title: a watch or unwatch beats a position
	// move; among those, the newest wins.
	winners := map[string]change{}
	for _, c := range changes {
		g := groups.group(c.title.allKeys())
		if g == "" {
			continue
		}
		best, ok := winners[g]
		if !ok || beats(c, best) {
			winners[g] = c
		}
	}

	// Where each endpoint has each title now.
	located := map[string]map[string]Record{}
	for name, recs := range cur {
		located[name] = map[string]Record{}
		for _, r := range recs {
			if g := groups.group(r.Title.allKeys()); g != "" {
				if _, taken := located[name][g]; !taken {
					located[name][g] = r
				}
			}
		}
	}

	// Changes that didn't reach every server: a failed write, or a server
	// that doesn't have the title yet. They stay out of the snapshot, so the
	// next run detects them again and retries; servers that already match
	// are skipped then.
	failedSources := map[string]map[string]bool{} // endpoint -> refs to retry
	markFailed := func(c change) {
		if failedSources[c.source] == nil {
			failedSources[c.source] = map[string]bool{}
		}
		failedSources[c.source][c.ref] = true
	}

	// Apply to every other endpoint, resolving refs in one batch each.
	keys := make([]string, 0, len(winners))
	for g := range winners {
		keys = append(keys, g)
	}
	sort.Strings(keys)
	for _, b := range bindings {
		name := b.Endpoint.Name()
		type pending struct {
			group string
			c     change
		}
		var todo []pending
		var needRef []Title
		var needIdx []int
		for _, g := range keys {
			c := winners[g]
			if c.source == name {
				continue
			}
			rec, has := located[name][g]
			switch c.kind {
			case changeWatched:
				if has && rec.Watched {
					continue
				}
			case changeUnwatched:
				if !has || (!rec.Watched && rec.Position == 0) {
					continue
				}
			case changePosition:
				if has && (rec.Watched || absDuration(rec.Position-c.position) < positionThreshold) {
					continue
				}
			}
			if !has {
				needIdx = append(needIdx, len(todo))
				needRef = append(needRef, c.title)
			}
			todo = append(todo, pending{group: g, c: c})
		}
		refs := map[int]string{}
		if len(needRef) > 0 {
			found, err := b.Endpoint.Resolve(ctx, b.Account, needRef)
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", name, err))
				for _, i := range needIdx {
					markFailed(todo[i].c)
				}
				found = nil
			}
			for n, i := range needIdx {
				if ref, ok := found[n]; ok {
					refs[i] = ref
				}
			}
		}
		for i, p := range todo {
			rec, has := located[name][p.group]
			ref := rec.Ref
			if !has {
				ref = refs[i]
			}
			if ref == "" {
				// Not in this server's library (yet). Retried each run, so
				// it syncs once the title is added there.
				result.Missing++
				markFailed(p.c)
				continue
			}
			var err error
			switch p.c.kind {
			case changeWatched:
				if err = b.Endpoint.MarkWatched(ctx, b.Account, ref, p.c.at); err == nil {
					result.Watched++
					cur[name][ref] = Record{Title: p.c.title, Ref: ref, Watched: true, WatchedAt: now}
				}
			case changeUnwatched:
				if err = b.Endpoint.MarkUnwatched(ctx, b.Account, ref); err == nil {
					result.Unwatched++
					delete(cur[name], ref)
				}
			case changePosition:
				if err = b.Endpoint.SetPosition(ctx, b.Account, ref, p.c.position, p.c.duration); err == nil {
					result.Positions++
					r := cur[name][ref]
					r.Title, r.Ref, r.Position, r.Duration, r.PositionAt = p.c.title, ref, p.c.position, p.c.duration, now
					cur[name][ref] = r
				}
			}
			if err != nil {
				result.Errors = append(result.Errors, fmt.Sprintf("%s %s: %v", name, p.c.title.label(), err))
				markFailed(p.c)
			}
		}
	}

	// Restore pending changes' previous state in the snapshot.
	for source, refs := range failedSources {
		for ref := range refs {
			if prev != nil && prev.Endpoints[source] != nil {
				if old, ok := prev.Endpoints[source][ref]; ok {
					cur[source][ref] = old
					continue
				}
			}
			delete(cur[source], ref)
		}
	}
	if err := saveSnapshot(ctx, e.Store, person, &Snapshot{TakenAt: now, Endpoints: cur}); err != nil {
		result.Errors = append(result.Errors, "could not save sync state: "+err.Error())
	}
	return result
}

// detect lists what changed on each endpoint since its last snapshot.
func (e *Engine) detect(prev *Snapshot, cur map[string]map[string]Record, bindings []Binding, firstSync string, now time.Time) []change {
	var changes []change
	stamp := func(t time.Time) time.Time {
		if t.IsZero() {
			return now
		}
		return t
	}
	additions := func(name string, recs map[string]Record) {
		for _, r := range recs {
			if r.Watched {
				changes = append(changes, change{kind: changeWatched, at: stamp(r.WatchedAt), source: name, ref: r.Ref, title: r.Title})
			} else if r.Position > 0 {
				changes = append(changes, change{kind: changePosition, at: stamp(r.PositionAt), source: name, ref: r.Ref, title: r.Title, position: r.Position, duration: r.Duration})
			}
		}
	}

	if prev == nil {
		// First run for this person.
		source := ""
		for _, b := range bindings {
			if b.Endpoint.Name() == firstSync {
				source = firstSync
			}
		}
		if source == "" {
			for name, recs := range cur {
				additions(name, recs)
			}
			return changes
		}
		// The source wins outright: everything it has is copied, and
		// anything watched elsewhere but not on the source is unwatched.
		additions(source, cur[source])
		var watchedOnSource []Title
		for _, r := range cur[source] {
			if r.Watched {
				watchedOnSource = append(watchedOnSource, r.Title)
			}
		}
		onSource := groupTitles(watchedOnSource)
		for name, recs := range cur {
			if name == source {
				continue
			}
			for _, r := range recs {
				if (r.Watched || r.Position > 0) && onSource.group(r.Title.allKeys()) == "" {
					changes = append(changes, change{kind: changeUnwatched, at: now, source: source, ref: "", title: r.Title})
				}
			}
		}
		return changes
	}

	for name, recs := range cur {
		before, known := prev.Endpoints[name]
		if !known {
			// A server added since the last run is merged in.
			additions(name, recs)
			continue
		}
		for ref, r := range recs {
			p, had := before[ref]
			switch {
			case r.Watched && (!had || !p.Watched):
				changes = append(changes, change{kind: changeWatched, at: stamp(r.WatchedAt), source: name, ref: ref, title: r.Title})
			case !r.Watched && r.Position > 0 && (!had || absDuration(r.Position-p.Position) >= positionThreshold):
				changes = append(changes, change{kind: changePosition, at: stamp(r.PositionAt), source: name, ref: ref, title: r.Title, position: r.Position, duration: r.Duration})
			}
		}
		for ref, p := range before {
			if !p.Watched {
				continue
			}
			// Gone from the watched list. A title being rewatched keeps a
			// position and is not an unwatch.
			if r, ok := recs[ref]; !ok || (!r.Watched && r.Position == 0) {
				changes = append(changes, change{kind: changeUnwatched, at: now, source: name, ref: ref, title: p.Title})
			}
		}
	}
	return changes
}

func beats(a, b change) bool {
	aState, bState := a.kind != changePosition, b.kind != changePosition
	if aState != bState {
		return aState
	}
	if !a.at.Equal(b.at) {
		return a.at.After(b.at)
	}
	return a.source < b.source // stable tie-break
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// groupTitles joins titles that share an ID key, then joins groups that
// share a file only when their identities agree: same kind and no
// conflicting movie or show IDs. Episode numbers may differ, which is the
// point: the same file numbered differently by TVDB and TMDB.
func groupTitles(titles []Title) *union {
	u := newUnion()
	nodes := make([]string, len(titles))
	for i, t := range titles {
		keys := t.Keys()
		if len(keys) == 0 {
			keys = t.FileKeys()[:min(1, len(t.Files))]
		}
		if len(keys) == 0 {
			continue
		}
		u.add(keys)
		nodes[i] = keys[0]
	}
	identity := map[string]map[string]string{} // root -> merged identity
	for i, t := range titles {
		if nodes[i] == "" {
			continue
		}
		root := u.find(nodes[i])
		if identity[root] == nil {
			identity[root] = map[string]string{}
		}
		for k, v := range t.identity() {
			identity[root][k] = v
		}
	}
	for i, t := range titles {
		if nodes[i] == "" {
			continue
		}
		for _, fk := range t.FileKeys() {
			mine := u.find(nodes[i])
			if _, seen := u.parent[fk]; !seen {
				u.add([]string{fk})
				u.parent[fk] = mine
				continue
			}
			other := u.find(fk)
			if other == mine || conflicts(identity[mine], identity[other]) {
				continue
			}
			u.parent[other] = mine
			for k, v := range identity[other] {
				identity[mine][k] = v
			}
			delete(identity, other)
		}
	}
	return u
}

func conflicts(a, b map[string]string) bool {
	for k, v := range a {
		if w, ok := b[k]; ok && w != v {
			return true
		}
	}
	return false
}

// union groups match keys: titles sharing any key are one title.
type union struct{ parent map[string]string }

func newUnion() *union { return &union{parent: map[string]string{}} }

func (u *union) find(k string) string {
	for u.parent[k] != k {
		u.parent[k] = u.parent[u.parent[k]]
		k = u.parent[k]
	}
	return k
}

func (u *union) add(keys []string) {
	for _, k := range keys {
		if _, ok := u.parent[k]; !ok {
			u.parent[k] = k
		}
	}
	for i := 1; i < len(keys); i++ {
		a, b := u.find(keys[0]), u.find(keys[i])
		if a != b {
			u.parent[b] = a
		}
	}
}

// group is the title's group, or "" when none of its keys are known.
func (u *union) group(keys []string) string {
	for _, k := range keys {
		if _, ok := u.parent[k]; ok {
			return u.find(k)
		}
	}
	return ""
}
