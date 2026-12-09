package swoop

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// localSourceRE matches a local module source in HCL (`source = "../x"`) or JSON (`"source": "./x"`), anywhere in a line: single-line blocks and minified JSON put it mid-line.
// Terraform treats a source as local only when it starts with ./ or ../, and provider sources never do, so no block parsing is needed.
var localSourceRE = regexp.MustCompile(`(?:^|[\s{,])"?source"?\s*[=:]\s*"(\.\.?/[^"]*)"`)

// LocalModuleDirs returns the absolute dirs of every local module the root calls, following module-to-module calls.
// It reads terraform's .terraform/modules/modules.json when init has written one, and otherwise scans the config for local sources.
// A referenced dir that doesn't exist is still returned: deleting a module's last file removes the dir, and that change has to reach the root.
func LocalModuleDirs(rootDir string) []string {
	rootDir = filepath.Clean(rootDir)
	if dirs, ok := manifestModuleDirs(rootDir); ok {
		return dirs
	}
	return scanModuleDirs(rootDir)
}

// manifestModuleDirs reads the module manifest terraform init writes.
// Remote modules, and local modules nested in them, are installed under .terraform and left out: their content is pinned by source and version, not by files in the repo.
func manifestModuleDirs(rootDir string) ([]string, bool) {
	data, err := os.ReadFile(filepath.Join(rootDir, ".terraform", "modules", "modules.json"))
	if err != nil {
		return nil, false
	}
	var manifest struct {
		Modules []struct {
			Key string `json:"Key"`
			Dir string `json:"Dir"`
		} `json:"Modules"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil || manifest.Modules == nil {
		return nil, false
	}
	installed := filepath.Join(rootDir, ".terraform") + string(filepath.Separator)
	seen := map[string]bool{rootDir: true}
	dirs := []string{}
	for _, m := range manifest.Modules {
		if m.Key == "" || m.Dir == "" {
			continue
		}
		dir := filepath.FromSlash(m.Dir)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(rootDir, dir)
		}
		dir = filepath.Clean(dir)
		if seen[dir] || strings.HasPrefix(dir+string(filepath.Separator), installed) {
			continue
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs, true
}

func scanModuleDirs(rootDir string) []string {
	seen := map[string]bool{rootDir: true}
	queue := []string{rootDir}
	var dirs []string
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		for _, src := range localSources(dir) {
			mod := filepath.Join(dir, src)
			if seen[mod] {
				continue
			}
			seen[mod] = true
			dirs = append(dirs, mod)
			if fi, err := os.Stat(mod); err == nil && fi.IsDir() {
				queue = append(queue, mod)
			}
		}
	}
	sort.Strings(dirs)
	return dirs
}

func localSources(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var srcs []string
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(name, ".tf") && !strings.HasSuffix(name, ".tf.json") {
			continue
		}
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			for _, m := range localSourceRE.FindAllStringSubmatch(scanner.Text(), -1) {
				srcs = append(srcs, m[1])
			}
		}
		_ = f.Close()
	}
	return srcs
}
