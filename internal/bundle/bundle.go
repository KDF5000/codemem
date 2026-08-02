package bundle

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

const Schema = 1

type Manifest struct {
	Schema     int      `json:"schema"`
	Format     string   `json:"format"`
	Repository string   `json:"repository"`
	Head       string   `json:"head"`
	Objects    []string `json:"objects"`
	Digest     string   `json:"digest"`
	Signer     string   `json:"signer,omitempty"`
}

var sensitivePattern = regexp.MustCompile(`(?i)(-----BEGIN [A-Z ]+ PRIVATE KEY-----|api[_-]?key\s*[:=]|secret\s*[:=]|password\s*[:=]|access[_-]?token\s*[:=])`)

func Export(s *store.Store, path, signer string, allowSensitive bool) (Manifest, error) {
	ids, err := reachableObjects(s)
	if err != nil {
		return Manifest{}, err
	}
	manifest := Manifest{Schema: Schema, Format: "codemem-objects-zip-v1", Repository: s.Root, Head: mustHead(s), Objects: ids, Signer: signer}
	var entries [][]byte
	for _, id := range ids {
		data, err := os.ReadFile(filepath.Join(s.ObjectsDir(), id[:2], id[2:]))
		if err != nil {
			return Manifest{}, err
		}
		if !allowSensitive && sensitivePattern.Match(data) {
			return Manifest{}, fmt.Errorf("sensitive-looking content in object %s; use --allow-sensitive only after review", id)
		}
		entries = append(entries, data)
	}
	manifest.Digest = manifestDigest(manifest)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Manifest{}, err
	}
	file, err := os.Create(path)
	if err != nil {
		return Manifest{}, err
	}
	zw := zip.NewWriter(file)
	manifestData, _ := json.MarshalIndent(manifest, "", "  ")
	mw, err := zw.Create("manifest.json")
	if err == nil {
		_, err = mw.Write(append(manifestData, '\n'))
	}
	for i, id := range ids {
		if err != nil {
			break
		}
		w, createErr := zw.Create(filepath.ToSlash(filepath.Join("objects", id[:2], id[2:])))
		if createErr != nil {
			err = createErr
			break
		}
		_, err = w.Write(entries[i])
	}
	if closeErr := zw.Close(); err == nil {
		err = closeErr
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return manifest, err
}

func Import(s *store.Store, path string, allowSensitive bool) (Manifest, error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return Manifest{}, err
	}
	defer reader.Close()
	var manifest Manifest
	for _, file := range reader.File {
		if file.Name != "manifest.json" {
			continue
		}
		r, err := file.Open()
		if err != nil {
			return Manifest{}, err
		}
		err = json.NewDecoder(r).Decode(&manifest)
		r.Close()
		if err != nil {
			return Manifest{}, err
		}
	}
	if manifest.Schema != Schema || manifest.Format != "codemem-objects-zip-v1" {
		return Manifest{}, fmt.Errorf("unsupported bundle format")
	}
	if manifest.Digest != manifestDigest(manifest) {
		return Manifest{}, fmt.Errorf("manifest digest mismatch")
	}
	wanted := map[string]bool{}
	for _, id := range manifest.Objects {
		wanted[id] = true
	}
	for _, file := range reader.File {
		if !strings.HasPrefix(file.Name, "objects/") {
			continue
		}
		id := strings.ReplaceAll(strings.TrimPrefix(file.Name, "objects/"), "/", "")
		if !wanted[id] {
			return Manifest{}, fmt.Errorf("unlisted object %s", id)
		}
		r, err := file.Open()
		if err != nil {
			return Manifest{}, err
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			return Manifest{}, err
		}
		if !allowSensitive && sensitivePattern.Match(data) {
			return Manifest{}, fmt.Errorf("sensitive-looking content in object %s", id)
		}
		if err := s.ImportRaw(id, data); err != nil {
			return Manifest{}, err
		}
		delete(wanted, id)
	}
	if len(wanted) != 0 {
		return Manifest{}, fmt.Errorf("bundle missing %d objects", len(wanted))
	}
	return manifest, nil
}

func Audit(path string) (Manifest, error) {
	reader, err := zip.OpenReader(path)
	if err != nil {
		return Manifest{}, err
	}
	defer reader.Close()
	var manifest Manifest
	for _, file := range reader.File {
		if file.Name != "manifest.json" {
			continue
		}
		r, err := file.Open()
		if err != nil {
			return Manifest{}, err
		}
		err = json.NewDecoder(r).Decode(&manifest)
		r.Close()
		if err != nil {
			return Manifest{}, err
		}
	}
	if manifest.Digest != manifestDigest(manifest) {
		return Manifest{}, fmt.Errorf("manifest digest mismatch")
	}
	for _, file := range reader.File {
		if !strings.HasPrefix(file.Name, "objects/") {
			continue
		}
		id := strings.ReplaceAll(strings.TrimPrefix(file.Name, "objects/"), "/", "")
		data, err := readZipFile(file)
		if err != nil {
			return Manifest{}, err
		}
		sum := sha256.Sum256(data)
		if hex.EncodeToString(sum[:]) != id {
			return Manifest{}, fmt.Errorf("object digest mismatch: %s", id)
		}
	}
	return manifest, nil
}

func reachableObjects(s *store.Store) ([]string, error) {
	set, err := s.Reachable("")
	if err != nil {
		return nil, err
	}
	commits, err := s.WalkCommits("")
	if err != nil {
		return nil, err
	}
	for _, commit := range commits {
		set[commit.ID] = true
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func mustHead(s *store.Store) string {
	head, _ := s.Head()
	return head
}

func manifestDigest(manifest Manifest) string {
	manifest.Digest = ""
	data, _ := json.Marshal(manifest)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readZipFile(file *zip.File) ([]byte, error) {
	r, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	return buf.Bytes(), err
}

var _ = model.SchemaVersion
