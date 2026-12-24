// Package markdown reads plan files (markdown with optional YAML
// frontmatter) from a directory or from GitLab repositories. Each file is one
// item; a plan whose status says done is not open work and is skipped.
package markdown

import (
	"context"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/jfryman/tally/internal/config"
	"github.com/jfryman/tally/internal/connector"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/normalize"
)

var (
	titleRx    = regexp.MustCompile(`(?m)^#\s+(.+?)\s*$`)
	statusRx   = regexp.MustCompile(`(?im)^\**status\**:?\**\s*(.+?)\s*$`)
	openBoxRx  = regexp.MustCompile(`(?m)^\s*[-*] \[ \]`)
	doneBoxRx  = regexp.MustCompile(`(?m)^\s*[-*] \[[xX]\]`)
	refRx      = regexp.MustCompile(`\b([A-Za-z0-9_.-]+/[A-Za-z0-9_./-]*[A-Za-z0-9_-])([#!]\d+)\b`)
	doneWordRx = regexp.MustCompile(`(?i)^\W*(done|complete|completed|closed|superseded|abandoned|shipped)\b`)
	reviewRx   = regexp.MustCompile(`(?i)\b(for review|decision pending|awaiting (a )?decision)\b`)
	blockedRx  = regexp.MustCompile(`(?i)\bblocked\b`)
	ideaRx     = regexp.MustCompile(`(?i)^\W*idea\b`)
	emptyRx    = regexp.MustCompile(`(?i)none recorded yet`)
)

// Front is the frontmatter tally reads; every key is optional.
type Front struct {
	Title     string `yaml:"title"`
	Status    string `yaml:"status"`
	Impact    int    `yaml:"impact"`
	Urgency   int    `yaml:"urgency"`
	Size      string `yaml:"size"`
	BlockedOn string `yaml:"blocked_on"`
	AgentOK   bool   `yaml:"agent_ok"`
	Due       string `yaml:"due"`
}

// File is one markdown file, from any backend.
type File struct {
	Project string // "" for a directory source
	Path    string // path relative to the root, slash-separated
	URL     string
	Updated time.Time
	Body    string
}

// Normalize turns a file into an Item. ok is false when the file is not
// open work (status done, or an empty placeholder).
func Normalize(c *config.Config, source string, f File) (model.Item, bool) {
	body := f.Body
	var fm Front
	if strings.HasPrefix(body, "---\n") {
		if end := strings.Index(body[4:], "\n---"); end >= 0 {
			_ = yaml.Unmarshal([]byte(body[4:4+end]), &fm) // tolerant: bad frontmatter is just ignored
			body = body[4+end+4:]
		}
	}
	if len(strings.TrimSpace(body)) < 40 || emptyRx.MatchString(body) && len(body) < 400 {
		return model.Item{}, false
	}
	status := fm.Status
	if status == "" {
		if m := statusRx.FindStringSubmatch(body); m != nil {
			status = strings.Trim(m[1], "* ")
		}
	}
	if doneWordRx.MatchString(status) {
		return model.Item{}, false
	}
	title := fm.Title
	if title == "" {
		if m := titleRx.FindStringSubmatch(body); m != nil {
			title = m[1]
		} else {
			title = path.Base(f.Path)
		}
	}
	ref := f.Path
	if f.Project != "" {
		ref = f.Project + ":" + f.Path
	}
	it := model.Item{
		Key: source + ":" + ref, Source: source, Kind: model.KindPlan, Project: f.Project, Ref: ref, URL: f.URL,
		Title: title, State: model.StateOpen, Updated: f.Updated.UTC(), LastHumanActivity: f.Updated.UTC(),
		Impact: fm.Impact, Urgency: fm.Urgency, Size: strings.ToUpper(fm.Size), BlockedOn: fm.BlockedOn, AgentOK: fm.AgentOK,
	}
	if fm.Due != "" {
		if d, err := time.Parse("2006-01-02", fm.Due); err == nil {
			it.Due = &d
		}
	}
	open, done := len(openBoxRx.FindAllString(body, -1)), len(doneBoxRx.FindAllString(body, -1))
	ex := status
	if open+done > 0 {
		ex = strings.TrimSpace(fmt.Sprintf("%s [%d/%d done]", status, done, open+done))
	}
	it.Excerpt = normalize.Excerpt(ex, 200)
	if strings.Contains("/"+f.Path, "/ideas/") || ideaRx.MatchString(status) {
		it.Kind, it.State = model.KindIdea, model.StateIdea
	}
	if it.BlockedOn == "" {
		it.BlockedOn = waitingOn(c, status)
	}
	refs := map[string]bool{}
	for _, m := range refRx.FindAllStringSubmatch(body, -1) {
		refs[m[1]+m[2]] = true
	}
	for r := range refs {
		it.Refs = append(it.Refs, r)
	}
	sort.Strings(it.Refs)
	normalize.Apply(c, &it)
	return it, true
}

// waitingOn reads "awaiting <name>", "needs <name>", "for review" etc. from a status line.
func waitingOn(c *config.Config, status string) string {
	if status == "" {
		return ""
	}
	names := []string{}
	for n := range c.Humans {
		names = append(names, n)
	}
	if c.Owner != "" {
		names = append(names, c.Owner)
	}
	sort.Strings(names)
	for _, n := range names {
		rx := regexp.MustCompile(`(?i)\b(awaiting|waiting (on|for)|waits (on|for)|needs|for|with)\s+(\w+\s+)?` + regexp.QuoteMeta(n) + `\b`)
		if rx.MatchString(status) {
			if h := c.HumanOf(n); h != "" {
				return h
			}
			return n
		}
	}
	if reviewRx.MatchString(status) {
		return c.Owner
	}
	if blockedRx.MatchString(status) {
		return "external"
	}
	return ""
}

// Connector reads one markdown source.
type Connector struct {
	cfg *config.Config
	src config.Source
	cl  *connector.Client // nil for a directory source

	mu    sync.Mutex
	cache map[string]File // GitLab blob id -> file (skips refetching unchanged blobs)
}

// New builds the connector. A GitLab-backed source needs url + a token.
func New(c *config.Config, s config.Source) (*Connector, error) {
	m := &Connector{cfg: c, src: s, cache: map[string]File{}}
	if s.Dir != "" {
		return m, nil
	}
	if _, err := s.Token(); err != nil {
		if s.Optional {
			return nil, fmt.Errorf("%w: %s: %v", connector.ErrDisabled, s.Name, err)
		}
		return nil, fmt.Errorf("%s: token: %w", s.Name, err)
	}
	m.cl = connector.NewClient(strings.TrimRight(s.URL, "/")+"/api/v4", "PRIVATE-TOKEN", s.Auth(""))
	return m, nil
}

// Name is the configured source name.
func (m *Connector) Name() string { return m.src.Name }

// Fetch reads every markdown file under the configured paths.
func (m *Connector) Fetch(ctx context.Context, _ map[string]connector.Prev) ([]model.Item, error) {
	var files []File
	var err error
	if m.src.Dir != "" {
		files, err = m.fromDir()
	} else {
		files, err = m.fromGitLab(ctx)
	}
	if err != nil {
		return nil, err
	}
	var items []model.Item
	for _, f := range files {
		if it, ok := Normalize(m.cfg, m.src.Name, f); ok {
			items = append(items, it)
		}
	}
	return items, nil
}

func (m *Connector) fromDir() ([]File, error) {
	var out []File
	for _, p := range m.src.Paths {
		root := filepath.Join(m.src.Dir, filepath.FromSlash(p))
		err := filepath.WalkDir(root, func(fp string, d fs.DirEntry, err error) error {
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				if fp != root && !m.src.Recursive {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".md") {
				return nil
			}
			b, err := os.ReadFile(fp)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(m.src.Dir, fp)
			rel = filepath.ToSlash(rel)
			u := "file://" + fp
			if m.src.LinkBase != "" {
				u = m.src.LinkBase + rel
			}
			out = append(out, File{Path: rel, URL: u, Updated: info.ModTime(), Body: string(b)})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

type glProject struct {
	ID                int    `json:"id"`
	PathWithNamespace string `json:"path_with_namespace"`
	DefaultBranch     string `json:"default_branch"`
	WebURL            string `json:"web_url"`
	Archived          bool   `json:"archived"`
}

type glTree struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Path string `json:"path"`
}

type glCommit struct {
	CommittedDate time.Time `json:"committed_date"`
}

func (m *Connector) fromGitLab(ctx context.Context) ([]File, error) {
	var projects []glProject
	if m.src.Project == "*" {
		ps, err := connector.GetAll[glProject](ctx, m.cl, "/projects?archived=false&simple=true&per_page=100", 0)
		if err != nil {
			return nil, fmt.Errorf("projects: %w", err)
		}
		projects = ps
	} else {
		var p glProject
		if _, err := m.cl.Get(ctx, "/projects/"+url.PathEscape(m.src.Project), &p); err != nil {
			return nil, fmt.Errorf("project %s: %w", m.src.Project, err)
		}
		projects = []glProject{p}
	}
	type job struct {
		p glProject
		t glTree
	}
	var jobs []job
	for _, p := range projects {
		if p.DefaultBranch == "" || p.Archived {
			continue
		}
		for _, dir := range m.src.Paths {
			tree, err := connector.GetAll[glTree](ctx, m.cl, fmt.Sprintf("/projects/%d/repository/tree?recursive=%t&per_page=100&path=%s&ref=%s",
				p.ID, m.src.Recursive, url.QueryEscape(dir), url.QueryEscape(p.DefaultBranch)), 0)
			if err != nil {
				if connector.IsNotFound(err) {
					continue
				}
				return nil, fmt.Errorf("tree %s/%s: %w", p.PathWithNamespace, dir, err)
			}
			for _, t := range tree {
				if t.Type == "blob" && strings.HasSuffix(t.Path, ".md") {
					jobs = append(jobs, job{p, t})
				}
			}
		}
	}
	files, err := connector.ParallelMap(ctx, 6, jobs, func(ctx context.Context, j job) (File, error) {
		m.mu.Lock()
		f, ok := m.cache[j.t.ID+"|"+j.p.PathWithNamespace+"|"+j.t.Path]
		m.mu.Unlock()
		if ok {
			return f, nil
		}
		var raw []byte
		if _, err := m.cl.Get(ctx, fmt.Sprintf("/projects/%d/repository/files/%s/raw?ref=%s", j.p.ID, url.PathEscape(j.t.Path), url.QueryEscape(j.p.DefaultBranch)), &raw); err != nil {
			return File{}, err
		}
		var commits []glCommit
		if _, err := m.cl.Get(ctx, fmt.Sprintf("/projects/%d/repository/commits?per_page=1&path=%s&ref_name=%s", j.p.ID, url.QueryEscape(j.t.Path), url.QueryEscape(j.p.DefaultBranch)), &commits); err != nil {
			return File{}, err
		}
		f = File{Path: j.t.Path, URL: j.p.WebURL + "/-/blob/" + j.p.DefaultBranch + "/" + j.t.Path, Body: string(raw)}
		if m.src.Project == "*" {
			f.Project = j.p.PathWithNamespace
		}
		if len(commits) > 0 {
			f.Updated = commits[0].CommittedDate
		}
		m.mu.Lock()
		m.cache[j.t.ID+"|"+j.p.PathWithNamespace+"|"+j.t.Path] = f
		m.mu.Unlock()
		return f, nil
	})
	return files, err
}
