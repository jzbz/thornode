package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Setting is one place a regression suite gives a mimir a value.
type Setting struct {
	Suite  string // path relative to test/regression/suites
	Key    string // normalized key (see NormKey)
	Value  int64
	Source string // "tx-mimir", "env" or "state" (a genesis mimir)
}

// NormKey folds the spellings the harness accepts for one mimir: mimir keys
// are case-insensitive, and `type: env` overrides use SNAKE_CASE.
func NormKey(k string) string {
	return strings.ToUpper(strings.ReplaceAll(k, "_", ""))
}

var (
	reTemplate = regexp.MustCompile(`\{\{-?\s*template\s+"([^"]+)"[^}]*-?\}\}`)
	reAction   = regexp.MustCompile(`\{\{[^}]*\}\}`)
	reSetVar   = regexp.MustCompile(`\$\{([A-Z0-9_]+)=([^}]+)\}`)
	reUseVar   = regexp.MustCompile(`\$\{([A-Z0-9_]+)\}`)
)

// scanSuites returns every mimir value set by the regression suites under
// root/test/regression/suites, through `tx-mimir` operations, genesis
// `mimirs` in `state` operations, and `env` overrides (mocknet reads both
// constants and unset mimirs from the environment).
func scanSuites(root string) ([]Setting, error) {
	regDir := filepath.Join(root, "test", "regression")
	suitesDir := filepath.Join(regDir, "suites")
	tmplDir := filepath.Join(regDir, "templates")

	var out []Setting
	err := filepath.WalkDir(suitesDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || (filepath.Ext(path) != ".yaml" && filepath.Ext(path) != ".yml") {
			return nil
		}
		rel, err := filepath.Rel(suitesDir, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		docs, err := renderSuite(string(raw), tmplDir)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		settings, err := settingsFromDocs(docs)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		for _, s := range settings {
			s.Suite = filepath.ToSlash(rel)
			out = append(out, s)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		return out[i].Suite < out[j].Suite
	})
	return out, nil
}

// renderSuite approximates the harness's rendering closely enough to decode
// the operations: inline `{{ template }}` includes, replace the remaining
// template actions (addresses, tx ids) with a placeholder, and expand
// `${VAR=value}` variables in file order.
func renderSuite(src, tmplDir string) ([]map[string]any, error) {
	var err error
	for depth := 0; reTemplate.MatchString(src); depth++ {
		if depth > 8 {
			return nil, errors.New("template includes nest too deeply")
		}
		src = reTemplate.ReplaceAllStringFunc(src, func(m string) string {
			name := reTemplate.FindStringSubmatch(m)[1]
			b, readErr := os.ReadFile(filepath.Join(tmplDir, name))
			if readErr != nil {
				err = readErr
				return ""
			}
			return strings.TrimRight(string(b), "\n")
		})
		if err != nil {
			return nil, err
		}
	}
	src = reAction.ReplaceAllString(src, "X")

	vars := map[string]string{}
	var buf bytes.Buffer
	for _, line := range strings.Split(src, "\n") {
		for _, m := range reSetVar.FindAllStringSubmatch(line, -1) {
			vars[m[1]] = m[2]
		}
		line = reSetVar.ReplaceAllString(line, "$2")
		line = reUseVar.ReplaceAllStringFunc(line, func(m string) string {
			if v, ok := vars[reUseVar.FindStringSubmatch(m)[1]]; ok {
				return v
			}
			return m
		})
		buf.WriteString(line + "\n")
	}

	var docs []map[string]any
	dec := yaml.NewDecoder(&buf)
	for {
		doc := map[string]any{}
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		docs = append(docs, doc)
	}
	return docs, nil
}

func settingsFromDocs(docs []map[string]any) ([]Setting, error) {
	var out []Setting
	addKV := func(source string, k, v any) error {
		key, ok := k.(string)
		if !ok || key == "" {
			return fmt.Errorf("mimir key %v is not a string", k)
		}
		// non-numeric values (string constants such as addresses) are not gates
		if val, ok := toInt(v); ok {
			out = append(out, Setting{Key: NormKey(key), Value: val, Source: source})
		}
		return nil
	}
	for _, doc := range docs {
		opType, _ := doc["type"].(string)
		switch opType {
		case "tx-mimir", "env":
			if err := addKV(opType, doc["key"], doc["value"]); err != nil {
				return nil, err
			}
		case "state":
			mimirs := dig(doc, "genesis", "app_state", "thorchain", "mimirs")
			list, _ := mimirs.([]any)
			for _, item := range list {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if err := addKV("state", m["key"], m["value"]); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

func dig(v any, path ...string) any {
	for _, p := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

func toInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	}
	return 0, false
}
