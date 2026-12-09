package main

// Every managed file has three versions:
//
//	last-applied  the git content HA was last in sync with (per file)
//	live          what Home Assistant runs now
//	target        the branch head, fetched
//
// A file needs a decision when live != target; it is "live changed",
// "target changed" or "both changed" depending on which side moved away
// from last-applied. The panel stages line-level picks into two buffers
// — live (from last-applied or target) and target (from applied live
// content) — and writes them only on an explicit apply or commit.
//
// Nothing is ever written sight unseen: the poll loop only fetches and
// recomputes. Apply and commit carry a token of the three versions the
// human reviewed and are refused if any of them changed since. On first
// run nothing is written: remote HEAD becomes the baseline and every
// difference shows up for the human to converge deliberately.
//
// The panel can switch the target to another branch — a pull request,
// say — to pull its changes into live. Last-applied stays anchored to the
// tracked branch: nothing is recorded while another branch is the
// target, so once back on the tracked branch, what was pulled shows as
// live changes until that branch is merged.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TMaYaD/ha-git-ops/diff3"
)

const (
	secretsSops  = "secrets.sops.yaml"
	secretsPlain = "secrets.yaml"
)

// Files whose change requires a core restart rather than a reload.
var restartFiles = map[string]bool{
	"configuration.yaml": true,
	secretsPlain:         true,
}

var reloadServices = map[string][2]string{
	"automations.yaml": {"automation", "reload"},
	"scenes.yaml":      {"scene", "reload"},
	"scripts.yaml":     {"script", "reload"},
}

// File kinds: which side moved away from last-applied.
const (
	kindLive   = "live"
	kindTarget = "target"
	kindBoth   = "both"
)

var (
	// ErrStale refuses a write built on versions that changed since the
	// panel loaded them.
	ErrStale = errors.New("changed since the panel loaded it — refresh and review again")
	// ErrRolledBack reports an apply undone by a failed config check.
	ErrRolledBack = errors.New("core config check failed; live files restored")
	// ErrInvalid reports an apply blocked before anything was written.
	ErrInvalid = errors.New("config check failed; nothing applied")
)

// FileState is one file that needs a decision.
type FileState struct {
	Rel                string
	Kind               string
	BaseCommit         string // commit last-applied was taken at
	BaseMoved          bool   // taken from a target other than the current one
	Base, Live, Target []byte
	Rows               []diff3.Row
	Token              string
}

type Status struct {
	Files           []FileState
	Branch          string // the target branch Files were computed against
	TargetSHA       string
	Error           string
	RestartRequired bool
	LastSync        string
}

type persistedState struct {
	// AppliedSHA is the head at which every file was last in sync.
	AppliedSHA string `json:"applied_sha"`
	// Baseline is each file's last-applied: a copy of its stored git
	// content, taken whenever the file converges and kept on disk, so it
	// survives the target moving to another repo, branch or subfolder —
	// even one that no longer exists. A file without an entry has never
	// been applied. nil until the first baseline is taken.
	Baseline map[string]baseEntry `json:"baseline"`
	// Target is the repo, branch and subfolder being tracked.
	Target *targetID `json:"target,omitempty"`
	// LegacyBaselines holds 0.6.0's per-file baseline commits, read once
	// to migrate into Baseline.
	LegacyBaselines map[string]string `json:"baselines,omitempty"`
}

type baseEntry struct {
	Blob   string   `json:"blob"`   // sha256 of the raw content in the baseline store
	Commit string   `json:"commit"` // commit the content was taken at
	Target targetID `json:"target"` // where that commit lives
}

type targetID struct {
	RepoURL   string `json:"repo_url"`
	Branch    string `json:"branch"`
	Subfolder string `json:"subfolder"`
}

type Reconciler struct {
	opts        Options
	ha          *HA
	repoDir     string
	configDir   string
	stateFile   string
	ageKeyFile  string
	sshKeyFile  string
	backupsDir  string
	snapshotDir string

	AgePub string
	SSHPub string

	mu       sync.Mutex
	state    persistedState
	status   Status
	notified map[string]bool // rels covered by the current drift notification
	alerted  string          // last apply failure notified
	// view is the branch the panel switched the target to; "" for the
	// tracked branch. It isn't persisted: a restart is back on the tracked
	// branch.
	view string
	seen atomic.Int64 // unix nanos of the last panel request
}

// viewIdle is how long the panel may be away before the target falls back
// from another branch to the tracked one, so drift reporting — off while
// another branch is the target — doesn't stay off behind a forgotten tab.
const viewIdle = 10 * time.Minute

func NewReconciler(opts Options, ha *HA) *Reconciler {
	r := &Reconciler{
		opts:        opts,
		ha:          ha,
		repoDir:     "/data/repo",
		configDir:   "/homeassistant",
		stateFile:   "/data/state.json",
		ageKeyFile:  "/data/age.key",
		sshKeyFile:  "/data/ssh/id_ed25519",
		backupsDir:  "/data/backups",
		snapshotDir: "/data/baseline",
	}
	if raw, err := os.ReadFile(r.stateFile); err == nil {
		_ = json.Unmarshal(raw, &r.state)
	}
	return r
}

// Snapshot returns a copy of the current status, the applied SHA and how
// many files' last-applied still comes from a previous target.
func (r *Reconciler) Snapshot() (Status, string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.status
	st.Files = append([]FileState(nil), r.status.Files...)
	moved := 0
	for _, e := range r.state.Baseline {
		if e.Target != r.target() {
			moved++
		}
	}
	return st, r.state.AppliedSHA, moved
}

func (r *Reconciler) target() targetID {
	return targetID{RepoURL: r.opts.RepoURL, Branch: r.opts.Branch, Subfolder: r.opts.Subfolder}
}

// targetBranch is the branch shown as target: the tracked one, or the one
// the panel switched to.
func (r *Reconciler) targetBranch() string {
	if r.view != "" {
		return r.view
	}
	return r.opts.Branch
}

// Seen records panel activity, which keeps a switched target alive.
func (r *Reconciler) Seen() { r.seen.Store(time.Now().UnixNano()) }

func (r *Reconciler) SetError(msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status.Error = msg
}

func (r *Reconciler) saveState() error {
	raw, _ := json.Marshal(r.state)
	return os.WriteFile(r.stateFile, raw, 0o644)
}

// ---------- setup ----------

func (r *Reconciler) EnsureKeys() error {
	if _, err := os.Stat(r.ageKeyFile); err != nil {
		if out, err := exec.Command("age-keygen", "-o", r.ageKeyFile).CombinedOutput(); err != nil {
			return fmt.Errorf("age-keygen: %v: %s", err, out)
		}
		_ = os.Chmod(r.ageKeyFile, 0o600)
	}
	pub, err := exec.Command("age-keygen", "-y", r.ageKeyFile).Output()
	if err != nil {
		return fmt.Errorf("age-keygen -y: %v", err)
	}
	r.AgePub = strings.TrimSpace(string(pub))

	if _, err := os.Stat(r.sshKeyFile); err != nil {
		if err := os.MkdirAll(filepath.Dir(r.sshKeyFile), 0o700); err != nil {
			return err
		}
		if out, err := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "",
			"-C", "ha-git-ops", "-f", r.sshKeyFile).CombinedOutput(); err != nil {
			return fmt.Errorf("ssh-keygen: %v: %s", err, out)
		}
	}
	sshPub, err := os.ReadFile(r.sshKeyFile + ".pub")
	if err != nil {
		return err
	}
	r.SSHPub = strings.TrimSpace(string(sshPub))

	log.Printf("age public key (add to .sops.yaml recipients, then `sops updatekeys`): %s", r.AgePub)
	log.Printf("ssh deploy key (add to the git host with write access): %s", r.SSHPub)
	return nil
}

// ---------- git plumbing ----------

func (r *Reconciler) gitEnv() []string {
	return append(os.Environ(),
		"GIT_SSH_COMMAND=ssh -i "+r.sshKeyFile+" -o StrictHostKeyChecking=accept-new",
		"HOME=/data",
	)
}

func (r *Reconciler) git(args ...string) (string, error) {
	return r.gitIn(r.repoDir, args...)
}

// gitIn runs git in dir; a clone runs in dir's parent.
func (r *Reconciler) gitIn(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if args[0] == "clone" {
		cmd = exec.Command("git", args...)
	}
	cmd.Env = r.gitEnv()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		return "", fmt.Errorf("git %s: %s%s", args[0], msg, r.accessHint(msg))
	}
	return out.String(), nil
}

// accessHint explains git host errors that mean the deploy key can't
// reach the repo. Over SSH, GitHub answers "Repository not found" when the
// key is valid but is a deploy key for a different repository — deploy
// keys belong to exactly one, so moving the config to another repo needs
// the key moved too.
func (r *Reconciler) accessHint(msg string) string {
	if !strings.Contains(msg, "Repository not found") &&
		!strings.Contains(msg, "Permission denied (publickey)") &&
		!strings.Contains(msg, "Could not read from remote repository") {
		return ""
	}
	hint := " — check repo_url, and that the add-on's ssh deploy key is added to " +
		"that repository with write access (a deploy key belongs to one repository only"
	if r.SSHPub != "" {
		hint += "; the key is " + r.SSHPub
	}
	return hint + ")"
}

// ensureRepo makes /data/repo a clone of the configured repo with the
// configured subfolder checked out, replacing a clone left over from a
// different repo_url or subfolder. Last-applied lives in the baseline
// store, not in the clone, so replacing it loses nothing — except for
// state from 0.6.0, which only recorded commits and is migrated from
// whichever clone is at hand first.
func (r *Reconciler) ensureRepo() error {
	if r.opts.RepoURL == "" {
		return fmt.Errorf("repo_url is not configured")
	}
	_, statErr := os.Stat(filepath.Join(r.repoDir, ".git"))
	exists := statErr == nil
	if exists {
		url, _ := r.git("remote", "get-url", "origin")
		sparse, _ := r.git("sparse-checkout", "list")
		url, sparse = strings.TrimSpace(url), strings.Trim(strings.TrimSpace(sparse), "/")
		matches := url == r.opts.RepoURL && sparse == r.opts.Subfolder
		from := targetID{RepoURL: url, Subfolder: sparse}
		if matches {
			from.Branch = r.opts.Branch
		}
		if err := r.migrateLegacy(from); err != nil {
			return err
		}
		if matches {
			return r.configureRepo()
		}
		log.Printf("clone at %s tracks %s:%s; re-cloning for %s:%s",
			r.repoDir, url, sparse, r.opts.RepoURL, r.opts.Subfolder)
	}
	// Clone beside the old one and swap only once it fully worked, so a
	// wrong repo_url or missing access leaves the working clone in place.
	fresh := r.repoDir + ".new"
	if err := os.RemoveAll(fresh); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"clone", "--filter=blob:none", "--no-checkout", "--branch", r.opts.Branch, r.opts.RepoURL, fresh},
		{"sparse-checkout", "set", r.opts.Subfolder},
		{"checkout", r.opts.Branch},
	} {
		if _, err := r.gitIn(fresh, args...); err != nil {
			_ = os.RemoveAll(fresh)
			return err
		}
	}
	if err := os.RemoveAll(r.repoDir); err != nil {
		return err
	}
	if err := os.Rename(fresh, r.repoDir); err != nil {
		return err
	}
	if !exists {
		// 0.6.0 state with its clone gone: the same target re-cloned still
		// has the commits.
		if err := r.migrateLegacy(r.target()); err != nil {
			return err
		}
	}
	return r.configureRepo()
}

// configureRepo applies the commit identity, which may change between
// restarts without anything else changing.
func (r *Reconciler) configureRepo() error {
	for _, args := range [][]string{
		{"config", "user.name", r.opts.CommitName},
		{"config", "user.email", r.opts.CommitEmail},
	} {
		if _, err := r.git(args...); err != nil {
			return err
		}
	}
	return nil
}

// migrateLegacy turns 0.6.0's baseline commits into stored last-applied
// content, read from the current clone, which tracks from. It does
// nothing once migrated, on a first run, or when the clone lacks the
// commits — Tick then starts a fresh baseline.
func (r *Reconciler) migrateLegacy(from targetID) error {
	if r.state.Baseline != nil || r.state.AppliedSHA == "" || !r.hasCommit(r.state.AppliedSHA) {
		return nil
	}
	rels, err := r.trackedRels(r.state.AppliedSHA, from.Subfolder)
	if err != nil {
		return err
	}
	for rel := range r.state.LegacyBaselines {
		rels = append(rels, rel)
	}
	base := map[string]baseEntry{}
	for _, rel := range rels {
		commit := r.state.AppliedSHA
		if sha, ok := r.state.LegacyBaselines[rel]; ok {
			commit = sha
		}
		raw := r.rawAt(commit, from.Subfolder, rel)
		if raw == nil {
			continue
		}
		blob, err := r.storeBlob(raw)
		if err != nil {
			return err
		}
		base[rel] = baseEntry{Blob: blob, Commit: commit, Target: from}
	}
	r.state.Baseline = base
	r.state.LegacyBaselines = nil
	log.Printf("migrated last-applied of %d file(s) from %.9s into the baseline store", len(base), r.state.AppliedSHA)
	return r.saveState()
}

// fetchRemote fetches branch and returns its head.
func (r *Reconciler) fetchRemote(branch string) (string, error) {
	if err := r.ensureRepo(); err != nil {
		return "", err
	}
	tracking := "refs/remotes/origin/" + branch
	if _, err := r.git("fetch", "origin", "+refs/heads/"+branch+":"+tracking); err != nil {
		return "", err
	}
	remote, err := r.git("rev-parse", tracking)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(remote), nil
}

// hasCommit reports whether sha is a commit in the clone.
func (r *Reconciler) hasCommit(sha string) bool {
	_, err := r.git("cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// rawAt returns rel's stored form (the secrets file still encrypted) at a
// git ref under subfolder sub; nil if absent.
func (r *Reconciler) rawAt(ref, sub, rel string) []byte {
	src := rel
	if rel == secretsPlain {
		src = secretsSops
	}
	cmd := exec.Command("git", "-C", r.repoDir, "show", ref+":"+sub+"/"+src)
	cmd.Env = r.gitEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return out
}

// atRef returns desired content at a git ref (nil if absent), in the
// same shape live() produces.
func (r *Reconciler) atRef(ref, rel string) []byte {
	return r.shape(rel, r.rawAt(ref, r.opts.Subfolder, rel), ref)
}

// shape turns a stored form into what live() produces: the secrets file
// decrypted, dashboards canonicalized. from labels errors.
func (r *Reconciler) shape(rel string, out []byte, from string) []byte {
	if out == nil {
		return nil
	}
	if rel == secretsPlain {
		dec, err := r.decrypt(out)
		if err != nil {
			log.Printf("sops decrypt failed: %v", err)
			return nil
		}
		return dec
	}
	if isDashboard(rel) || isRegistry(rel) {
		canon, err := CanonYAML(out)
		if err != nil {
			log.Printf("canonicalize %s@%.9s failed: %v", rel, from, err)
			return nil
		}
		return canon
	}
	return out
}

func (r *Reconciler) decrypt(blob []byte) ([]byte, error) {
	cmd := exec.Command("sops", "--decrypt",
		"--input-type", "yaml", "--output-type", "yaml", "/dev/stdin")
	cmd.Env = append(os.Environ(),
		"SOPS_AGE_KEY_FILE="+r.ageKeyFile, "HOME=/data")
	cmd.Stdin = bytes.NewReader(blob)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s", strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// trackedRels lists the files tracked in git at ref under subfolder sub,
// in live-file naming.
func (r *Reconciler) trackedRels(ref, sub string) ([]string, error) {
	out, err := r.git("ls-tree", "-r", "--name-only", ref, "--", sub)
	if err != nil {
		return nil, err
	}
	var rels []string
	for _, p := range strings.Split(strings.TrimSpace(out), "\n") {
		if p == "" {
			continue
		}
		rel := strings.TrimPrefix(p, sub+"/")
		if rel == secretsSops {
			rel = secretsPlain
		}
		rels = append(rels, rel)
	}
	return rels, nil
}

// managedRels is the union of rel-paths tracked in git at ref (in
// live-file naming) and live storage-mode dashboards, so click-ops
// dashboards not yet in git surface as adoptable drift.
func (r *Reconciler) managedRels(ref string) ([]string, error) {
	rels, err := r.trackedRels(ref, r.opts.Subfolder)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, rel := range rels {
		seen[rel] = true
	}
	dbs, err := r.liveDashboards()
	if err != nil {
		return nil, err
	}
	for rel := range dbs {
		if !seen[rel] {
			rels = append(rels, rel)
		}
	}
	for _, def := range registries {
		if !seen[def.rel] && r.registryLive(def.rel) != nil {
			rels = append(rels, def.rel)
		}
	}
	sort.Strings(rels)
	return rels, nil
}

func (r *Reconciler) live(rel string) []byte {
	if isDashboard(rel) {
		return r.dashboardLive(rel)
	}
	if isRegistry(rel) {
		return r.registryLive(rel)
	}
	b, err := os.ReadFile(filepath.Join(r.configDir, rel))
	if err != nil {
		return nil
	}
	return b
}

// writeLive materializes desired content on the live side; nil content
// means deletion.
func (r *Reconciler) writeLive(rel string, content []byte) error {
	if isDashboard(rel) {
		return r.dashboardWrite(rel, content)
	}
	if isRegistry(rel) {
		return r.registryWrite(rel, content)
	}
	target := filepath.Join(r.configDir, rel)
	if content == nil {
		return os.Remove(target)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, content, 0o644)
}

// writeRepo stages content for rel in the repo worktree; nil removes it.
// The secrets file is re-encrypted with the repo's .sops.yaml recipients
// so the operator key can still decrypt; rules match by path.
func (r *Reconciler) writeRepo(rel string, content []byte) error {
	src := rel
	if rel == secretsPlain {
		src = secretsSops
	}
	gitPath := r.opts.Subfolder + "/" + src
	if content == nil {
		_, err := r.git("rm", "-q", "--ignore-unmatch", gitPath)
		return err
	}
	out := filepath.Join(r.repoDir, r.opts.Subfolder, src)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if rel == secretsPlain {
		if err := os.WriteFile(out, content, 0o600); err != nil {
			return err
		}
		cmd := exec.Command("sops", "--encrypt", "--in-place", out)
		cmd.Dir = r.repoDir
		cmd.Env = append(os.Environ(), "HOME=/data")
		if o, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("sops encrypt: %v: %s", err, o)
		}
	} else if err := os.WriteFile(out, content, 0o644); err != nil {
		return err
	}
	_, err := r.git("add", gitPath)
	return err
}

// ---------- three-way state ----------

// same treats an absent file and an empty one as different.
func same(a, b []byte) bool {
	return (a == nil) == (b == nil) && bytes.Equal(a, b)
}

// storeBlob saves raw content in the baseline store under its hash.
func (r *Reconciler) storeBlob(raw []byte) (string, error) {
	sum := sha256.Sum256(raw)
	blob := hex.EncodeToString(sum[:])
	path := filepath.Join(r.snapshotDir, blob)
	if _, err := os.Stat(path); err == nil {
		return blob, nil
	}
	if err := os.MkdirAll(r.snapshotDir, 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return "", err
	}
	return blob, os.Rename(tmp, path)
}

// baseContent is rel's last-applied content, nil if never applied.
func (r *Reconciler) baseContent(rel string) []byte {
	e, ok := r.state.Baseline[rel]
	if !ok {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(r.snapshotDir, e.Blob))
	if err != nil {
		log.Printf("baseline of %s unreadable: %v", rel, err)
		return nil
	}
	return r.shape(rel, raw, e.Commit)
}

// applied records rel's content at commit on the current target as its
// last-applied; absent content clears it.
func (r *Reconciler) applied(rel, commit string) error {
	raw := r.rawAt(commit, r.opts.Subfolder, rel)
	if raw == nil {
		delete(r.state.Baseline, rel)
		return nil
	}
	blob, err := r.storeBlob(raw)
	if err != nil {
		return err
	}
	r.state.Baseline[rel] = baseEntry{Blob: blob, Commit: commit, Target: r.target()}
	return nil
}

// pruneBlobs removes stored content no file refers to any more — e.g. the
// last-applied of a previous target once its files converged on the new
// one.
func (r *Reconciler) pruneBlobs() {
	keep := map[string]bool{}
	for _, e := range r.state.Baseline {
		keep[e.Blob] = true
	}
	entries, err := os.ReadDir(r.snapshotDir)
	if err != nil {
		return
	}
	for _, d := range entries {
		if !keep[d.Name()] {
			_ = os.Remove(filepath.Join(r.snapshotDir, d.Name()))
		}
	}
}

// token fingerprints the three versions a decision was made on.
func token(vs ...[]byte) string {
	h := sha256.New()
	for _, v := range vs {
		if v == nil {
			h.Write([]byte{0})
			continue
		}
		fmt.Fprintf(h, "\x01%d:", len(v))
		h.Write(v)
	}
	return hex.EncodeToString(h.Sum(nil))[:20]
}

func (r *Reconciler) fileState(rel, remote string) FileState {
	e := r.state.Baseline[rel]
	b, l, t := r.baseContent(rel), r.live(rel), r.atRef(remote, rel)
	fs := FileState{Rel: rel, BaseCommit: e.Commit, Base: b, Live: l, Target: t}
	fs.BaseMoved = b != nil && e.Target != r.target()
	if same(l, t) {
		return fs
	}
	lc, tc := !same(l, b), !same(t, b)
	switch {
	case lc && tc:
		fs.Kind = kindBoth
	case lc:
		fs.Kind = kindLive
	default:
		fs.Kind = kindTarget
	}
	fs.Rows = diff3.Align(diff3.Lines(b), diff3.Lines(l), diff3.Lines(t))
	fs.Token = token(b, l, t)
	return fs
}

// computeLocked rebuilds the per-file state against remote, the head of
// the target branch. On the tracked branch, a file whose live content
// matches target is in sync, so that content is now its last-applied;
// once no file is behind remote, AppliedSHA moves there. Another branch
// moves neither.
func (r *Reconciler) computeLocked(remote string) error {
	tracked := r.view == ""
	rels, err := r.managedRels(remote)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, rel := range rels {
		seen[rel] = true
	}
	for rel := range r.state.Baseline {
		if !seen[rel] {
			rels = append(rels, rel)
		}
	}
	sort.Strings(rels)

	var files []FileState
	dirty, behind := false, false
	for _, rel := range rels {
		fs := r.fileState(rel, remote)
		if fs.Kind == "" {
			if tracked && (!same(fs.Base, fs.Target) || fs.BaseMoved) {
				if err := r.applied(rel, remote); err != nil {
					return err
				}
				dirty = true
			}
			continue
		}
		if fs.Kind != kindLive {
			behind = true
		}
		files = append(files, fs)
	}
	if tracked && !behind && r.state.AppliedSHA != remote {
		// Nothing user-visible would change by moving the baseline (e.g. a
		// sops re-encryption to the same plaintext, or commits live already
		// matches): fast-forward without touching HA.
		log.Printf("fast-forwarded baseline to %.9s", remote)
		r.state.AppliedSHA = remote
		dirty = true
	}
	if dirty {
		r.pruneBlobs()
		if err := r.saveState(); err != nil {
			return err
		}
	}
	r.status.Files = files
	r.status.Branch = r.targetBranch()
	r.status.TargetSHA = remote
	return nil
}

// Tick fetches upstream and recomputes. It never writes to live HA —
// upstream commits wait as reviewable target changes until an explicit
// apply.
func (r *Reconciler) Tick() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.view != "" && time.Since(time.Unix(0, r.seen.Load())) > viewIdle {
		log.Printf("panel idle: target back from %s to %s", r.view, r.opts.Branch)
		r.view = ""
	}
	return r.tickLocked()
}

// tickLocked fetches and recomputes. The baseline is always taken on the
// tracked branch; a switched target whose branch is gone (a merged and
// deleted pull request) falls back to it.
func (r *Reconciler) tickLocked() error {
	tracked, err := r.fetchRemote(r.opts.Branch)
	if err != nil {
		return err
	}
	if err := r.baselineLocked(tracked); err != nil {
		return err
	}
	remote, note := tracked, ""
	if r.view != "" {
		if head, err := r.fetchRemote(r.view); err == nil {
			remote = head
		} else {
			log.Printf("target %s unavailable, back to %s: %v", r.view, r.opts.Branch, err)
			note = fmt.Sprintf("%s could not be fetched, so the target is back on %s: %v", r.view, r.opts.Branch, err)
			r.view = ""
		}
	}
	if err := r.computeLocked(remote); err != nil {
		return err
	}
	r.status.Error = note
	r.finishLocked()
	return nil
}

// View switches the target to branch — e.g. a pull request, to pull its
// changes into live — or back to the tracked branch for branch "" or the
// tracked one itself. A branch that can't be fetched leaves the target
// as it was.
func (r *Reconciler) View(branch string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if branch = strings.TrimSpace(branch); branch == r.opts.Branch {
		branch = ""
	}
	if branch != "" {
		if err := r.checkBranch(branch); err != nil {
			return err
		}
		if _, err := r.fetchRemote(branch); err != nil {
			return err
		}
	}
	prev := r.view
	r.view = branch
	r.Seen()
	if err := r.tickLocked(); err != nil {
		r.view = prev
		return err
	}
	return nil
}

// Branch is a branch on origin and its head.
type Branch struct {
	Name string `json:"name"`
	SHA  string `json:"sha"`
}

// Branches lists origin's branches, sorted by name.
func (r *Reconciler) Branches() ([]Branch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out, err := r.git("ls-remote", "--heads", "origin")
	if err != nil {
		return nil, err
	}
	var bs []Branch
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && strings.HasPrefix(f[1], "refs/heads/") {
			bs = append(bs, Branch{Name: strings.TrimPrefix(f[1], "refs/heads/"), SHA: f[0]})
		}
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].Name < bs[j].Name })
	return bs, nil
}

func (r *Reconciler) checkBranch(branch string) error {
	// Outside the clone, which may not exist yet.
	if err := exec.Command("git", "check-ref-format", "refs/heads/"+branch).Run(); err != nil || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	return nil
}

// baselineLocked takes the first baseline at remote without writing
// anything — on a first run, or when 0.6.0 state couldn't be migrated
// because its commits are gone — and records the target being tracked.
// When the target moved, last-applied stays as stored until each file
// converges on the new one.
func (r *Reconciler) baselineLocked(remote string) error {
	id := r.target()
	moved := r.state.Target != nil && *r.state.Target != id
	dirty := r.state.Target == nil || moved
	if r.state.Baseline == nil {
		lost := r.state.AppliedSHA
		rels, err := r.trackedRels(remote, r.opts.Subfolder)
		if err != nil {
			return err
		}
		r.state = persistedState{AppliedSHA: remote, Baseline: map[string]baseEntry{}}
		for _, rel := range rels {
			if err := r.applied(rel, remote); err != nil {
				return err
			}
		}
		dirty, moved = true, false
		if lost == "" {
			log.Printf("baselined at %.9s without applying (first run)", remote)
		} else {
			log.Printf("last-applied commit %.9s is gone; baselined at %.9s without applying", lost, remote)
			r.ha.Persist("GitOps: baseline reset", fmt.Sprintf(
				"The last-applied commit %.9s is no longer reachable and there was "+
					"no stored copy of it, so the add-on baselined at %.9s without "+
					"writing anything.", lost, remote), "")
		}
	}
	if !moved && r.state.Target == nil {
		// First target recorded: report a move when what was applied came
		// from somewhere else (0.6.0 state migrated from a stale clone).
		for _, e := range r.state.Baseline {
			moved = moved || e.Target != id
		}
	}
	if moved {
		log.Printf("target is now %s %s:%s; last-applied kept until each file converges",
			id.RepoURL, id.Branch, id.Subfolder)
		r.ha.Persist("GitOps: target changed", fmt.Sprintf(
			"Now tracking `%s` on branch `%s` in `%s`. Each file keeps what was "+
				"last applied from the previous target until it converges on the "+
				"new one, so the panel still shows which side changed.",
			id.Subfolder, id.Branch, id.RepoURL), "")
	}
	if !dirty {
		return nil
	}
	r.state.Target = &id
	return r.saveState()
}

// finishLocked publishes the recomputed state. Drift is reported against
// the tracked branch only; another branch as target leaves the sensor and
// notification as they were.
func (r *Reconciler) finishLocked() {
	if r.view == "" {
		r.publish()
		r.notifyDrift()
	}
	r.status.LastSync = time.Now().Format("2006-01-02 15:04:05")
}

func (r *Reconciler) RefreshNow() error { return r.Tick() }

// ---------- writes ----------

// Picks stages one file's buffer: row index → the column it takes.
type Picks struct {
	Rel   string
	Token string
	Rows  map[int]diff3.Col
}

// resolve rebuilds a file's current state and checks it is the one the
// picks were made on. Only files the panel was shown can be written.
func (r *Reconciler) resolve(p Picks, remote string, allowed ...diff3.Col) (FileState, error) {
	known := false
	for _, f := range r.status.Files {
		if f.Rel == p.Rel {
			known = true
		}
	}
	if !known {
		return FileState{}, fmt.Errorf("%s: %w", p.Rel, ErrStale)
	}
	fs := r.fileState(p.Rel, remote)
	if fs.Token != p.Token {
		return FileState{}, fmt.Errorf("%s: %w", p.Rel, ErrStale)
	}
	for i, c := range p.Rows {
		ok := false
		for _, a := range allowed {
			ok = ok || c == a
		}
		if !ok || i < 0 || i >= len(fs.Rows) {
			return FileState{}, fmt.Errorf("%s: invalid pick for row %d", p.Rel, i)
		}
	}
	return fs, nil
}

// ApplyLive writes the staged live buffer: each file's live content with
// the picked rows taken from last-applied or target.
func (r *Reconciler) ApplyLive(picks []Picks) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	remote := r.status.TargetSHA
	want := map[string][]byte{}
	for _, p := range picks {
		fs, err := r.resolve(p, remote, diff3.Base, diff3.Target)
		if err != nil {
			return err
		}
		want[p.Rel] = diff3.Compose(fs.Rows, diff3.Live, p.Rows)
	}
	applyErr := r.applyLocked(want)
	if err := r.computeLocked(remote); err != nil {
		return err
	}
	r.finishLocked()
	return applyErr
}

// AutoApply applies target to every file only git changed — the
// auto_apply policy. Files changed live are left for a human, and so is
// everything while the target is another branch than the tracked one.
func (r *Reconciler) AutoApply() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.view != "" {
		return nil
	}
	remote := r.status.TargetSHA
	want := map[string][]byte{}
	for _, f := range r.status.Files {
		if fs := r.fileState(f.Rel, remote); fs.Kind == kindTarget {
			want[f.Rel] = fs.Target
		}
	}
	if len(want) == 0 {
		return nil
	}
	applyErr := r.applyLocked(want)
	if err := r.computeLocked(remote); err != nil {
		return err
	}
	r.finishLocked()
	return applyErr
}

// applyLocked writes desired live contents: checked first (nothing is
// written if any file fails), backed up, written to disk and
// core-checked (rolled back on failure), then pushed over the websocket
// and activated via targeted reloads. Dashboards and registries go last
// because a websocket write is live at once — a core-check failure must
// stop them from ever reaching HA.
func (r *Reconciler) applyLocked(want map[string][]byte) error {
	var files, ws []string
	for _, rel := range sortedKeys(want) {
		if same(r.live(rel), want[rel]) {
			continue
		}
		if isDashboard(rel) || isRegistry(rel) {
			ws = append(ws, rel)
		} else {
			files = append(files, rel)
		}
	}
	if len(files)+len(ws) == 0 {
		return nil
	}
	if err := r.checkLocked(append(append([]string{}, files...), ws...), want); err != nil {
		r.alert("GitOps apply blocked", err.Error()+"\n\nNothing was written; fix the files and apply again.")
		return err
	}

	backupDir := filepath.Join(r.backupsDir, time.Now().Format("20060102-150405"))
	saved := map[string][]byte{}
	var written []string
	rollback := func() {
		for _, rel := range written {
			if err := r.writeLive(rel, saved[rel]); err != nil {
				log.Printf("rollback %s: %v", rel, err)
			}
		}
	}
	write := func(rel string) error {
		liveB := r.live(rel)
		if liveB != nil {
			if err := os.MkdirAll(backupDir, 0o700); err != nil {
				return err
			}
			name := strings.ReplaceAll(rel, "/", "__")
			if err := os.WriteFile(filepath.Join(backupDir, name), liveB, 0o600); err != nil {
				return err
			}
		}
		saved[rel] = liveB
		if err := r.writeLive(rel, want[rel]); err != nil {
			return fmt.Errorf("apply %s: %w", rel, err)
		}
		written = append(written, rel)
		return nil
	}

	for _, rel := range files {
		if err := write(rel); err != nil {
			rollback()
			return err
		}
	}
	if len(written) > 0 {
		ok, msg, err := r.ha.CoreCheck()
		if err != nil {
			rollback()
			return err
		}
		if !ok {
			rollback()
			if msg != "" {
				err = fmt.Errorf("%w: %s", ErrRolledBack, msg)
			} else {
				err = ErrRolledBack
			}
			note := strings.Join(written, ", ") + " failed core config check; live files restored."
			if msg != "" {
				note += "\n\n" + msg
			}
			r.alert("GitOps apply rolled back", note)
			return err
		}
	}
	for _, rel := range ws {
		if err := write(rel); err != nil {
			rollback()
			return err
		}
	}
	r.alerted = ""
	r.activate(written)
	log.Printf("applied to live: %v", written)
	return nil
}

// alert notifies of a failed apply once per distinct failure, so
// auto_apply retrying the same bad commit every poll doesn't re-push it.
func (r *Reconciler) alert(title, message string) {
	if r.alerted == title+message {
		return
	}
	r.alerted = title + message
	r.ha.Notify(title, message, "")
}

// CommitBranch is where commits go unless the panel names another
// branch: commit_branch, or else the target branch itself.
func (r *Reconciler) CommitBranch() string {
	if b := strings.TrimSpace(r.opts.CommitBranch); b != "" {
		return b
	}
	return r.opts.Branch
}

// CommitTarget commits the staged target buffer — each file's target
// content with the picked rows taken from live — and pushes it to branch
// ("" for CommitBranch, or the target branch when the panel switched it).
// Any branch other than the target is a proposal (see propose): the target
// doesn't move, so the files keep showing as live changes until the
// branch is merged.
func (r *Reconciler) CommitTarget(picks []Picks, message, branch string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	target := r.targetBranch()
	if branch = strings.TrimSpace(branch); branch == "" {
		branch = r.CommitBranch()
		if r.view != "" {
			branch = r.view
		}
	}
	if r.view != "" && branch == r.opts.Branch {
		// The commit would carry the rest of the switched-to branch with it.
		return fmt.Errorf("the target is %s, so commits build on it — switch the target back to %s to commit there", target, branch)
	}
	remote, err := r.fetchRemote(target)
	if err != nil {
		return err
	}
	if remote != r.status.TargetSHA {
		return fmt.Errorf("target moved to %.9s: %w", remote, ErrStale)
	}
	if err := r.checkBranch(branch); err != nil {
		return err
	}
	if target != r.opts.Branch {
		// Commits build on the switched-to branch; the clone always ends
		// back at the tracked one.
		defer func() { _, _ = r.git("reset", "--hard", "origin/"+r.opts.Branch) }()
	}
	// Start from a clean worktree at the remote head so leftovers from a
	// previously failed commit (staged files, unpushed commits) can't
	// poison this attempt.
	if _, err := r.git("reset", "--hard", "origin/"+target); err != nil {
		return err
	}
	var rels []string
	for _, p := range picks {
		fs, err := r.resolve(p, remote, diff3.Live)
		if err != nil {
			return err
		}
		if err := r.writeRepo(p.Rel, diff3.Compose(fs.Rows, diff3.Target, p.Rows)); err != nil {
			return err
		}
		rels = append(rels, p.Rel)
	}
	head := remote
	if _, err := r.git("diff", "--cached", "--quiet"); err == nil {
		// Nothing staged — the repo already matches (e.g. a retried
		// commit that had in fact been pushed). Recompute and move on.
		log.Printf("commit: nothing to commit for %v", rels)
	} else {
		if message == "" {
			message = "promote: " + strings.Join(rels, ", ")
		}
		if _, err := r.git("commit", "-m", message); err != nil {
			return err
		}
		if branch != target {
			err := r.propose(branch, remote, message)
			// The commit was only a vehicle; the clone stays at the target.
			_, _ = r.git("reset", "--hard", "origin/"+r.opts.Branch)
			if err != nil {
				return err
			}
		} else {
			if _, err := r.git("push", "origin", "HEAD:"+target); err != nil {
				_, _ = r.git("reset", "--hard", "origin/"+r.opts.Branch)
				return fmt.Errorf("push failed, worktree reset — refresh and retry: %v", err)
			}
			out, err := r.git("rev-parse", "HEAD")
			if err != nil {
				return err
			}
			head = strings.TrimSpace(out)
		}
	}
	if err := r.computeLocked(head); err != nil {
		return err
	}
	r.finishLocked()
	return nil
}

// propose pushes HEAD — a commit on the target head remote — to branch,
// e.g. for a pull request into the target. A new branch, or one the
// target already contains (a merged PR), starts from that commit. An open
// branch keeps what it already proposes: the change is merged onto its
// tip with remote as the merge base, so promoting more lines later adds
// to the branch instead of reverting earlier proposals.
func (r *Reconciler) propose(branch, remote, message string) error {
	out, err := r.git("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	commit := strings.TrimSpace(out)
	ref := "refs/heads/" + branch
	out, err = r.git("ls-remote", "--heads", "origin", ref)
	if err != nil {
		return err
	}
	if f := strings.Fields(out); len(f) > 0 {
		tip := f[0]
		if _, err := r.git("fetch", "origin", ref); err != nil {
			return err
		}
		if _, err := r.git("merge-base", "--is-ancestor", tip, remote); err != nil {
			// The branch has commits the target lacks: build on them.
			out, err := r.git("merge-tree", "--write-tree", "--merge-base="+remote, tip, commit)
			if err != nil {
				return fmt.Errorf("%s already changes the same lines differently — "+
					"commit to a new branch, or merge or delete %s first", branch, branch)
			}
			tree := strings.Fields(out)[0]
			if old, _ := r.git("rev-parse", tip+"^{tree}"); strings.TrimSpace(old) == tree {
				log.Printf("commit: %s already proposes this change", branch)
				return nil
			}
			out, err = r.git("commit-tree", tree, "-p", tip, "-m", message)
			if err != nil {
				return err
			}
			commit = strings.TrimSpace(out)
		}
	}
	if _, err := r.git("push", "origin", commit+":"+ref); err != nil {
		return fmt.Errorf("push to %s failed — refresh and retry: %v", branch, err)
	}
	log.Printf("committed %.9s to %s (target %s unchanged)", commit, branch, r.targetBranch())
	return nil
}

// activate reloads what it can and flags a restart for what it can't.
// Dashboards and registries need nothing: websocket writes are
// immediately live.
func (r *Reconciler) activate(all []string) {
	var rels []string
	for _, rel := range all {
		if !isDashboard(rel) && !isRegistry(rel) {
			rels = append(rels, rel)
		}
	}
	if len(rels) == 0 {
		return
	}
	needsRestart := false
	for _, rel := range rels {
		if restartFiles[rel] {
			needsRestart = true
		}
	}
	if needsRestart {
		if r.opts.AutoRestartCore {
			r.ha.CoreRestart()
			r.status.RestartRequired = false
		} else {
			r.status.RestartRequired = true
			r.ha.Notify("GitOps: restart required",
				"configuration.yaml or secrets.yaml changed; restart Home Assistant to activate.", "")
		}
		return
	}
	reloaded := map[[2]string]bool{}
	allMapped := true
	for _, rel := range rels {
		svc, ok := reloadServices[rel]
		if !ok {
			allMapped = false
			continue
		}
		if !reloaded[svc] {
			r.ha.CallService(svc[0], svc[1], nil)
			reloaded[svc] = true
		}
	}
	if !allMapped {
		r.ha.CallService("homeassistant", "reload_all", nil)
	}
}

// ---------- reporting ----------

func (r *Reconciler) byKind(kind string) []string {
	var out []string
	for _, f := range r.status.Files {
		if f.Kind == kind {
			out = append(out, f.Rel)
		}
	}
	return out
}

func (r *Reconciler) publish() {
	sha := r.state.AppliedSHA
	if len(sha) > 9 {
		sha = sha[:9]
	}
	r.ha.SetState("sensor.ha_gitops_drift", fmt.Sprint(len(r.status.Files)), map[string]any{
		"friendly_name":    "GitOps drift",
		"icon":             "mdi:source-branch-sync",
		"drift":            r.byKind(kindLive),
		"incoming":         r.byKind(kindTarget),
		"conflicts":        r.byKind(kindBoth),
		"applied_sha":      sha,
		"restart_required": r.status.RestartRequired,
	})
}

const (
	driftNotifyTitle = "GitOps: drift detected"
	driftNotifyCTA   = "Open GitOps"
)

var kindReason = map[string]string{
	kindLive:   "changed in HA",
	kindTarget: "changed in git",
	kindBoth:   "changed in both git and HA",
}

// notifyDrift maintains one persistent notification listing every file
// that needs a human decision. It only touches HA when the set changes:
// new files push through notify_service too, a shrinking set refreshes
// the notification silently, and an empty set dismisses it. In-memory
// tracking means an add-on restart re-notifies once, which doubles as a
// reminder. Git-only changes are excluded under auto_apply — those files
// resolve on their own moments later and would only generate push noise.
func (r *Reconciler) notifyDrift() {
	if !r.opts.NotifyDrift {
		return
	}
	current := map[string]string{}
	for _, f := range r.status.Files {
		if f.Kind == kindTarget && r.opts.AutoApply {
			continue
		}
		current[f.Rel] = kindReason[f.Kind]
	}

	if len(current) == 0 {
		if len(r.notified) > 0 {
			r.ha.Dismiss(driftNotifyTitle)
			r.notified = nil
		}
		return
	}
	hasNew := false
	for rel := range current {
		if !r.notified[rel] {
			hasNew = true
		}
	}
	if !hasNew && len(current) == len(r.notified) {
		return // same set as already notified
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%d file(s) differ between git and HA:\n", len(current))
	for _, rel := range sortedKeys(current) {
		fmt.Fprintf(&b, "- %s — %s\n", rel, current[rel])
	}
	b.WriteString("\nApply or commit them in the GitOps panel.")
	if hasNew {
		r.ha.Notify(driftNotifyTitle, b.String(), driftNotifyCTA)
	} else {
		r.ha.Persist(driftNotifyTitle, b.String(), driftNotifyCTA)
	}
	r.notified = map[string]bool{}
	for rel := range current {
		r.notified[rel] = true
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
