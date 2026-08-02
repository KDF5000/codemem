package command

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/KDF5000/codemem/internal/bundle"
	"github.com/KDF5000/codemem/internal/index"
	"github.com/KDF5000/codemem/internal/model"
	"github.com/KDF5000/codemem/internal/store"
)

func (a *App) bundle(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: codemem bundle export|import|audit PATH")
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	switch args[0] {
	case "export":
		set := flags("bundle export", a.Err)
		signer := set.String("signer", "", "human or service signer label")
		allow := set.Bool("allow-sensitive", false, "allow sensitive-looking content after review")
		if err := set.Parse(args[1:]); err != nil || set.NArg() != 1 {
			return errors.New("usage: codemem bundle export PATH [--signer NAME] [--allow-sensitive]")
		}
		manifest, err := bundle.Export(s, set.Arg(0), *signer, *allow)
		if err != nil {
			return err
		}
		return writeJSON(a.Out, manifest)
	case "import":
		set := flags("bundle import", a.Err)
		allow := set.Bool("allow-sensitive", false, "allow sensitive-looking content after review")
		if err := set.Parse(args[1:]); err != nil || set.NArg() != 1 {
			return errors.New("usage: codemem bundle import PATH [--allow-sensitive]")
		}
		manifest, err := bundle.Import(s, set.Arg(0), *allow)
		if err != nil {
			return err
		}
		if _, err := index.Rebuild(s); err != nil {
			return err
		}
		return writeJSON(a.Out, manifest)
	case "audit":
		if len(args) != 2 {
			return errors.New("usage: codemem bundle audit PATH")
		}
		manifest, err := bundle.Audit(args[1])
		if err != nil {
			return err
		}
		return writeJSON(a.Out, manifest)
	default:
		return fmt.Errorf("unknown bundle command %q", args[0])
	}
}

func (a *App) knowledge(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: codemem knowledge branch|merge")
	}
	s, err := store.Open(".")
	if err != nil {
		return err
	}
	switch args[0] {
	case "branch":
		if len(args) < 2 {
			return errors.New("usage: codemem knowledge branch create NAME | list")
		}
		switch args[1] {
		case "create":
			if len(args) != 3 || !validRefName(args[2]) {
				return errors.New("usage: codemem knowledge branch create NAME")
			}
			id, err := s.Head()
			if err != nil {
				return err
			}
			if err := s.WriteRef(filepath.Join("heads", args[2]), id); err != nil {
				return err
			}
			return writeJSON(a.Out, map[string]any{"branch": args[2], "head": id})
		case "list":
			branches, err := listBranches(s)
			if err != nil {
				return err
			}
			return writeJSON(a.Out, branches)
		default:
			return errors.New("usage: codemem knowledge branch create NAME | list")
		}
	case "merge":
		if len(args) != 2 || !validRefName(args[1]) {
			return errors.New("usage: codemem knowledge merge NAME")
		}
		target, err := s.ReadRef(filepath.Join("heads", args[1]))
		if err != nil || target == "" {
			return fmt.Errorf("unknown knowledge branch %q", args[1])
		}
		current, err := s.Head()
		if err != nil {
			return err
		}
		if current == target {
			return writeJSON(a.Out, map[string]any{"head": current, "merged": false, "reason": "already current"})
		}
		merge := model.KnowledgeCommit{Type: "knowledge_commit", Schema: model.SchemaVersion, Parents: []string{current, target}, CodeState: s.CodeState(), Changes: model.Changes{}, Message: "Merge knowledge branch " + args[1], CreatedAt: model.Now()}
		id, err := s.Put(merge)
		if err != nil {
			return err
		}
		ok, err := s.CASHead(current, id)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("knowledge HEAD changed during merge")
		}
		if _, err := index.Rebuild(s); err != nil {
			return err
		}
		return writeJSON(a.Out, map[string]any{"head": id, "merged": true, "branch": args[1], "parents": []string{current, target}})
	default:
		return fmt.Errorf("unknown knowledge command %q", args[0])
	}
}

func validRefName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "/\\. ") && name != "main"
}

func listBranches(s *store.Store) ([]map[string]string, error) {
	root := filepath.Join(s.Dir(), "refs", "heads")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return []map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var result []map[string]string
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == "main" {
			continue
		}
		id, err := s.ReadRef(filepath.Join("heads", entry.Name()))
		if err != nil {
			return nil, err
		}
		result = append(result, map[string]string{"name": entry.Name(), "head": id})
	}
	sort.Slice(result, func(i, j int) bool { return result[i]["name"] < result[j]["name"] })
	return result, nil
}
