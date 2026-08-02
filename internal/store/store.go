package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KDF5000/codemem/internal/model"
)

const Directory = ".codemem"

type Store struct {
	Root string
}

func Discover(start string) (string, error) {
	absolute, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	if root := git(absolute, "rev-parse", "--show-toplevel"); root != "" {
		return root, nil
	}
	current := absolute
	for {
		if info, err := os.Stat(filepath.Join(current, Directory)); err == nil && info.IsDir() {
			return current, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return absolute, nil
}

func Open(start string) (*Store, error) {
	root, err := Discover(start)
	if err != nil {
		return nil, err
	}
	s := &Store{Root: root}
	if info, err := os.Stat(s.Dir()); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("codemem is not initialized in %s", root)
	}
	return s, nil
}

func Init(root string) (*Store, string, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, "", err
	}
	s := &Store{Root: absolute}
	if _, err := os.Stat(s.Dir()); !errors.Is(err, os.ErrNotExist) {
		return nil, "", fmt.Errorf("already initialized: %s", s.Dir())
	}
	for _, dir := range []string{s.ObjectsDir(), filepath.Dir(s.HeadPath()), filepath.Join(s.Dir(), "exports")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, "", err
		}
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), ".gitignore"), []byte("cache/\n"), 0o644); err != nil {
		return nil, "", err
	}
	config := map[string]any{
		"schema":        model.SchemaVersion,
		"repository_id": fmt.Sprintf("%x", sha256.Sum256([]byte(absolute)))[:16],
		"object_format": "canonical-json-sha256",
		"created_at":    model.Now(),
	}
	if err := writeJSON(filepath.Join(s.Dir(), "config.json"), config); err != nil {
		return nil, "", err
	}
	initial := model.KnowledgeCommit{
		Type: "knowledge_commit", Schema: model.SchemaVersion,
		Parents: []string{}, CodeState: s.CodeState(), Changes: model.Changes{},
		Message: "Initialize codemem", CreatedAt: model.Now(),
	}
	head, err := s.Put(initial)
	if err != nil {
		return nil, "", err
	}
	if err := s.SetHead(head); err != nil {
		return nil, "", err
	}
	return s, head, nil
}

func (s *Store) Dir() string        { return filepath.Join(s.Root, Directory) }
func (s *Store) ObjectsDir() string { return filepath.Join(s.Dir(), "objects") }
func (s *Store) HeadPath() string   { return filepath.Join(s.Dir(), "refs", "heads", "main") }
func (s *Store) ChangePath() string {
	return filepath.Join(s.Dir(), "refs", "changes", "current")
}

func (s *Store) DBPath() string {
	if gitDir := git(s.Root, "rev-parse", "--git-dir"); gitDir != "" {
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(s.Root, gitDir)
		}
		return filepath.Join(gitDir, "codemem", "index.sqlite")
	}
	return filepath.Join(s.Dir(), "cache", "index.sqlite")
}

func canonicalJSON(value any) ([]byte, error) {
	// encoding/json sorts map keys and structs have stable field order.
	return json.Marshal(value)
}

func ID(value any) (string, error) {
	data, err := canonicalJSON(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (s *Store) Put(value any) (string, error) {
	data, err := canonicalJSON(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	id := hex.EncodeToString(sum[:])
	path := s.objectPath(id)
	if _, err := os.Stat(path); err == nil {
		return id, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return "", err
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, err = temp.Write(data); err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	if err := os.Rename(name, path); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) Get(id string, target any) error {
	resolved, err := s.Resolve(id)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(s.objectPath(resolved))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

// ImportRaw stores a previously serialized immutable object after validating
// that its content hash matches id. It is used by portable knowledge bundles.
func (s *Store) ImportRaw(id string, data []byte) error {
	if len(id) != 64 {
		return fmt.Errorf("invalid object id %q", id)
	}
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], mustDecode(id)) {
		return fmt.Errorf("object hash mismatch: %s", id)
	}
	path := s.objectPath(id)
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-object-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}

func (s *Store) Raw(id string) (map[string]any, error) {
	var value map[string]any
	if err := s.Get(id, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func (s *Store) Resolve(prefix string) (string, error) {
	if len(prefix) == 64 {
		if _, err := os.Stat(s.objectPath(prefix)); err != nil {
			return "", fmt.Errorf("unknown object %s", prefix)
		}
		return prefix, nil
	}
	ids, err := s.IDs()
	if err != nil {
		return "", err
	}
	var matches []string
	for _, id := range ids {
		if strings.HasPrefix(id, prefix) {
			matches = append(matches, id)
		}
	}
	if len(matches) == 0 {
		return "", fmt.Errorf("unknown object prefix %s", prefix)
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("ambiguous object prefix %s", prefix)
	}
	return matches[0], nil
}

func (s *Store) IDs() ([]string, error) {
	var ids []string
	err := filepath.WalkDir(s.ObjectsDir(), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".tmp-") {
			return nil
		}
		relative, err := filepath.Rel(s.ObjectsDir(), path)
		if err != nil {
			return err
		}
		parts := strings.Split(filepath.ToSlash(relative), "/")
		if len(parts) == 2 && len(parts[0]) == 2 {
			ids = append(ids, parts[0]+parts[1])
		}
		return nil
	})
	sort.Strings(ids)
	return ids, err
}

func (s *Store) Head() (string, error) {
	data, err := os.ReadFile(s.HeadPath())
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func (s *Store) SetHead(id string) error {
	return os.WriteFile(s.HeadPath(), []byte(id+"\n"), 0o644)
}

func (s *Store) CurrentChange() (string, error) {
	data, err := os.ReadFile(s.ChangePath())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func (s *Store) SetCurrentChange(id string) error {
	if err := os.MkdirAll(filepath.Dir(s.ChangePath()), 0o755); err != nil {
		return err
	}
	return os.WriteFile(s.ChangePath(), []byte(id+"\n"), 0o644)
}

func (s *Store) ClearCurrentChange() error {
	err := os.Remove(s.ChangePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *Store) Commit(additions, relations []string, message, author string) (string, error) {
	head, err := s.Head()
	if err != nil {
		return "", err
	}
	commit := model.KnowledgeCommit{
		Type: "knowledge_commit", Schema: model.SchemaVersion, Parents: []string{head},
		CodeState: s.CodeState(), Changes: model.Changes{Add: additions, Relations: relations},
		Message: message, Author: author, CreatedAt: model.Now(),
	}
	id, err := s.Put(commit)
	if err != nil {
		return "", err
	}
	return id, s.SetHead(id)
}

func (s *Store) CodeState() model.CodeState {
	diff := gitBytes(s.Root, "diff", "--binary", "--", ":(exclude).codemem")
	staged := gitBytes(s.Root, "diff", "--cached", "--binary", "--", ":(exclude).codemem")
	patch := append(append([]byte{}, diff...), staged...)
	state := model.CodeState{BaseCommit: git(s.Root, "rev-parse", "HEAD"), Branch: git(s.Root, "branch", "--show-current")}
	if len(patch) > 0 {
		sum := sha256.Sum256(patch)
		state.DirtyPatch = hex.EncodeToString(sum[:])
	}
	return state
}

func (s *Store) WalkCommits(start string) ([]CommitWithID, error) {
	if start == "" {
		var err error
		start, err = s.Head()
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		start, err = s.Resolve(start)
		if err != nil {
			return nil, err
		}
	}
	pending, seen := []string{start}, map[string]bool{}
	var result []CommitWithID
	for len(pending) > 0 {
		id := pending[0]
		pending = pending[1:]
		if seen[id] {
			continue
		}
		seen[id] = true
		var commit model.KnowledgeCommit
		if err := s.Get(id, &commit); err != nil {
			return nil, err
		}
		if commit.Type != "knowledge_commit" {
			continue
		}
		result = append(result, CommitWithID{ID: id, Commit: commit})
		pending = append(pending, commit.Parents...)
	}
	return result, nil
}

type CommitWithID struct {
	ID     string                `json:"id"`
	Commit model.KnowledgeCommit `json:"commit"`
}

func (s *Store) Reachable(start string) (map[string]bool, error) {
	commits, err := s.WalkCommits(start)
	if err != nil {
		return nil, err
	}
	result := map[string]bool{}
	for _, item := range commits {
		for _, id := range item.Commit.Changes.Add {
			result[id] = true
		}
		for _, id := range item.Commit.Changes.Relations {
			result[id] = true
		}
	}
	return result, nil
}

type IntegrityReport struct {
	Schema    int      `json:"schema"`
	Objects   int      `json:"objects"`
	Commits   int      `json:"commits"`
	Reachable int      `json:"reachable"`
	Orphans   int      `json:"orphans"`
	OrphanIDs []string `json:"orphan_ids,omitempty"`
}

func (s *Store) Verify() error {
	_, err := s.Integrity()
	return err
}

// Integrity verifies object hashes, commit references, and every object
// reachable from the knowledge HEAD. Objects not reachable from that DAG are
// reported as orphans rather than treated as corruption: interrupted writes
// and superseded history are intentionally retained for auditability.
func (s *Store) Integrity() (IntegrityReport, error) {
	ids, err := s.IDs()
	if err != nil {
		return IntegrityReport{}, err
	}
	for _, id := range ids {
		data, err := os.ReadFile(s.objectPath(id))
		if err != nil {
			return IntegrityReport{}, err
		}
		sum := sha256.Sum256(data)
		if bytes.Equal(sum[:], mustDecode(id)) == false {
			return IntegrityReport{}, fmt.Errorf("object hash mismatch: %s", id)
		}
	}
	commits, err := s.WalkCommits("")
	if err != nil {
		return IntegrityReport{}, err
	}
	live := map[string]bool{}
	for _, item := range commits {
		live[item.ID] = true
		for _, id := range item.Commit.Changes.Add {
			live[id] = true
		}
		for _, id := range item.Commit.Changes.Relations {
			live[id] = true
		}
	}
	for id := range live {
		if _, err := s.Raw(id); err != nil {
			return IntegrityReport{}, fmt.Errorf("reachable object %s: %w", id, err)
		}
	}
	var orphans []string
	for _, id := range ids {
		if !live[id] {
			orphans = append(orphans, id)
		}
	}
	return IntegrityReport{Schema: model.SchemaVersion, Objects: len(ids), Commits: len(commits), Reachable: len(live), Orphans: len(orphans), OrphanIDs: orphans}, nil
}

func (s *Store) objectPath(id string) string {
	return filepath.Join(s.ObjectsDir(), id[:2], id[2:])
}

func mustDecode(value string) []byte {
	result, _ := hex.DecodeString(value)
	return result
}

func git(root string, args ...string) string {
	return strings.TrimSpace(string(gitBytes(root, args...)))
}

func gitBytes(root string, args ...string) []byte {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	output, err := cmd.Output()
	if err != nil {
		return nil
	}
	return output
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}

// --- Ref helpers (for discovery checkpoint and named refs) --------------------

// RefPath returns the on-disk path for a named ref under .codemem/refs/<name>.
// The name uses "/" separators (e.g. "discovery/current").
func (s *Store) RefPath(name string) string {
	return filepath.ToSlash(filepath.Join(s.Dir(), "refs", name))
}

// ReadRef reads the contents of a named ref. If the file does not exist it
// returns ("", "", nil) — callers can distinguish "empty ref" from error.
func (s *Store) ReadRef(name string) (string, error) {
	p := s.RefPath(name)
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// WriteRef writes id into a named ref, creating parent directories as needed.
func (s *Store) WriteRef(name, id string) error {
	p := s.RefPath(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(id+"\n"), 0o644)
}

// CASRef atomically swaps a named ref from expectedOld to newID.
// Returns (false, nil) if current ref != expectedOld.
// Uses read-then-write-then-rename under the assumption that the caller holds
// the discovery advisory lock — concurrent mutation cannot happen between the
// read and the rename when the lock is held.
func (s *Store) CASRef(name, expectedOld, newID string) (bool, error) {
	current, err := s.ReadRef(name)
	if err != nil {
		return false, err
	}
	if current != expectedOld {
		return false, nil
	}
	p := s.RefPath(name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-ref-*")
	if err != nil {
		return false, err
	}
	tname := tmp.Name()
	defer os.Remove(tname)
	if _, err := tmp.Write([]byte(newID + "\n")); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(tname, p); err != nil {
		return false, err
	}
	return true, nil
}

// CASHead compare-and-swaps the knowledge HEAD ref (refs/heads/main).
// Wraps CASRef with the canonical HEAD ref name.
func (s *Store) CASHead(expectedOld, newID string) (bool, error) {
	return s.CASRef("heads/main", expectedOld, newID)
}
