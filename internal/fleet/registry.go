package fleet

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/filipecabaco/snowglobe/internal/daemon"
)

// Registry is the fleets a daemon knows, like a compose project list: each a snowglobe.toml,
// added from where it is or written in the daemon's own directory (fleets/NAME/snowglobe.toml),
// kept in fleets.json. A fleet that made something carries its name on it (FleetLabel), so a
// fleet whose file was never added still shows, without a file.
type Registry struct {
	dir string
	mu  sync.Mutex
}

// Entry is a known fleet's file.
type Entry struct {
	Name string `json:"name"`
	File string `json:"file"`
	// Its text was last written by a request from another host: applied, it is held to that
	// host's policy, whoever applies it. A local write, or adding the file again, clears it.
	Remote bool `json:"remote,omitempty"`
}

// NewRegistry keeps the fleets of the daemon whose directory is dir.
func NewRegistry(dir string) *Registry { return &Registry{dir: dir} }

func (r *Registry) path() string { return filepath.Join(r.dir, "fleets.json") }

// load is the added fleets: none before the first is added, and an error for a fleets.json that
// can't be read or doesn't parse, so that it is never saved over (it would drop every entry).
func (r *Registry) load() ([]Entry, error) {
	var es []Entry
	data, err := os.ReadFile(r.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &es); err != nil {
		return nil, fmt.Errorf("%s: %w", r.path(), err)
	}
	return es, nil
}

func (r *Registry) save(es []Entry) error {
	sort.Slice(es, func(i, j int) bool { return es[i].Name < es[j].Name })
	data, _ := json.MarshalIndent(es, "", "  ")
	tmp := r.path() + ".tmp" // callers hold mu
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.path())
}

// File is fleet name's file, if it was added.
func (r *Registry) File(name string) (string, bool) {
	e, ok := r.entry(name)
	return e.File, ok
}

func (r *Registry) entry(name string) (Entry, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// A registry that can't be read knows no file: what would then add one refuses (load's error)
	es, _ := r.load()
	for _, e := range es {
		if e.Name == name {
			return e, true
		}
	}
	return Entry{}, false
}

// owned says whether file is one the daemon wrote, in its own directory.
func (r *Registry) owned(file string) bool {
	return strings.HasPrefix(file, filepath.Join(r.dir, "fleets")+string(filepath.Separator))
}

// Add adds the fleet file at path (a full path): its name is the fleet's.
func (r *Registry) Add(path string) (*Entry, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("file: a fleet file's full path on the daemon's host")
	}
	f, err := Load(path)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	es, err := r.load()
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if e.Name == f.Name {
			if e.File == path {
				return &e, nil
			}
			return nil, fmt.Errorf("a fleet called %s is added already, from %s", f.Name, e.File)
		}
	}
	e := Entry{Name: f.Name, File: path}
	return &e, r.save(append(es, e))
}

// adopt drops the remote mark of an added fleet: its owner added it again.
func (r *Registry) adopt(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	es, err := r.load()
	if err != nil {
		return err
	}
	for i := range es {
		if es[i].Name == name && es[i].Remote {
			es[i].Remote = false
			return r.save(es)
		}
	}
	return nil
}

// Write checks text as fleet name's file and writes it: over its file if it was added, else as a
// new one in the daemon's directory, which it adds. Its name must be name (or none).
func (r *Registry) Write(name, text string) (*Entry, error) {
	return r.write(name, text, false, false)
}

// write is Write for a request: remote marks the fleet as another host's, and create refuses one
// that exists. The lock is held throughout, so of two writes of one name each is whole.
func (r *Registry) write(name, text string, remote, create bool) (*Entry, error) {
	if !nameRE.MatchString(name) {
		return nil, fmt.Errorf("name %q: letters, digits, - and _", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	es, err := r.load()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(es, func(e Entry) bool { return e.Name == name })
	if i >= 0 && create {
		return nil, fmt.Errorf("a fleet called %s exists: change its file instead", name)
	}
	path := filepath.Join(r.dir, "fleets", name, "snowglobe.toml")
	if i >= 0 {
		path = es[i].File
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // G703: the registry's own file, or one in the directory of a name nameRE checked
		return nil, err
	}
	// Checked where it goes (its relative paths are from there), then put in place
	out, err := os.CreateTemp(filepath.Dir(path), ".snowglobe-*.toml.new")
	if err != nil {
		return nil, err
	}
	tmp := out.Name()
	_, err = out.WriteString(text)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp) //nolint:gosec // G703: the registry's own file, or one in the directory of a name nameRE checked
		return nil, err
	}
	f, err := Load(tmp)
	if err == nil && f.Name != name && f.Name != filepath.Base(filepath.Dir(tmp)) {
		err = fmt.Errorf("name = %q in the file: this fleet is %s", f.Name, name)
	}
	if err == nil && f.Name != name {
		// No name in it: the directory's, which a new fleet's is; an added file's may differ
		text = fmt.Sprintf("name = %q\n", name) + text
		// Not put in place without the name line the fleet is known by
		err = os.WriteFile(tmp, []byte(text), 0o600) //nolint:gosec // G703: tmp is in the fleet's own directory, whose name nameRE checked
	}
	if err != nil {
		_ = os.Remove(tmp) //nolint:gosec // G703: the registry's own file, or one in the directory of a name nameRE checked
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil { //nolint:gosec // G703: the registry's own file, or one in the directory of a name nameRE checked
		return nil, err
	}
	e := Entry{Name: name, File: path, Remote: remote}
	if i < 0 {
		return &e, r.save(append(es, e))
	}
	if es[i] == e {
		return &e, nil
	}
	es[i] = e
	return &e, r.save(es)
}

// Forget drops fleet name from the list (its file stays where it is, unless the daemon wrote it).
func (r *Registry) Forget(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	es, err := r.load()
	if err != nil {
		return err
	}
	for i, e := range es {
		if e.Name == name {
			if strings.HasPrefix(e.File, filepath.Join(r.dir, "fleets")+string(filepath.Separator)) {
				_ = os.RemoveAll(filepath.Dir(e.File))
			}
			return r.save(append(es[:i], es[i+1:]...))
		}
	}
	return daemon.ErrNotFound("fleet " + name)
}

// Fleets is every fleet the daemon knows: added ones, and ones only their labels name, each with
// what of it the daemon has and what its plan would do. mayBuild is what each may have built (its
// File's mayBuild).
func (r *Registry) Fleets(api API, mayBuild func(e Entry) func(dir string) error) ([]daemon.FleetInfo, error) {
	r.mu.Lock()
	es, err := r.load()
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	counts, err := labelled(api)
	if err != nil {
		return nil, err
	}
	out := []daemon.FleetInfo{}
	seen := map[string]bool{}
	for _, e := range es {
		seen[e.Name] = true
		info := daemon.FleetInfo{Name: e.Name, File: e.File, Objects: counts[e.Name], Owned: strings.HasPrefix(e.File, filepath.Join(r.dir, "fleets"))}
		if f, err := Load(e.File); err != nil {
			info.Error = err.Error()
		} else {
			f.mayBuild = mayBuild(e)
			if p, err := f.Plan(api); err != nil {
				info.Error = err.Error()
			} else {
				info.Pending = len(p.Steps)
			}
		}
		info.Instances, _ = Instances(api, e.Name)
		out = append(out, info)
	}
	for name, n := range counts {
		if !seen[name] {
			inst, _ := Instances(api, name)
			out = append(out, daemon.FleetInfo{Name: name, Objects: n, Instances: inst})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// labelled counts what the daemon has of each fleet.
func labelled(api API) (map[string]int, error) {
	n := map[string]int{}
	ts, err := api.Templates()
	if err != nil {
		return nil, err
	}
	for i := range ts {
		t := &ts[i]
		if f := t.Labels[FleetLabel]; f != "" {
			n[f]++
		}
	}
	ss, err := api.Services()
	if err != nil {
		return nil, err
	}
	for i := range ss {
		s := &ss[i]
		if f := s.Labels[FleetLabel]; f != "" {
			n[f]++
		}
	}
	ms, err := api.Machines(nil)
	if err != nil {
		return nil, err
	}
	for i := range ms {
		m := &ms[i]
		if f := m.Labels[FleetLabel]; f != "" && m.Labels[EntryLabel] != "" {
			n[f]++
		}
	}
	ls, err := api.Links()
	if err != nil {
		return nil, err
	}
	for i := range ls {
		l := &ls[i]
		if f := l.Labels[FleetLabel]; f != "" {
			n[f]++
		}
	}
	return n, nil
}

// readText is a fleet file's text (at most 1 MiB).
func readText(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G703: an added fleet's file, which routes.go's reach checked
	if err != nil {
		return "", err
	}
	if len(data) > 1<<20 {
		return "", fmt.Errorf("%s: more than 1 MiB", path)
	}
	return string(data), nil
}
