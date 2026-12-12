package mcpserver

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

var (
	mcpToolCountRe = regexp.MustCompile(`(?i)\b([a-z0-9-]+)\s+tools\b`)
	agentsListRe   = regexp.MustCompile(`(?is)\b([a-z0-9-]+)\s+tools:\s*([^.]+)\.`)
)

var numberWords = map[string]int{
	"zero": 0, "one": 1, "two": 2, "three": 3, "four": 4,
	"five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9,
	"ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14,
	"fifteen": 15, "sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19,
	"twenty": 20, "thirty": 30, "forty": 40, "fifty": 50,
	"sixty": 60, "seventy": 70, "eighty": 80, "ninety": 90,
}

func parseCountToken(tok string) (int, bool) {
	s := strings.ToLower(strings.TrimSpace(tok))
	if n, err := strconv.Atoi(s); err == nil {
		return n, true
	}
	if n, ok := numberWords[s]; ok {
		return n, true
	}
	if parts := strings.Split(s, "-"); len(parts) == 2 {
		tens, ok1 := numberWords[parts[0]]
		ones, ok2 := numberWords[parts[1]]
		if ok1 && ok2 && tens >= 20 && ones < 10 {
			return tens + ones, true
		}
	}
	return 0, false
}

// expandAgentsToolList parses the `·`-separated list in docs/AGENTS.md such as
// "sandbox create/discard/keep/extend · project list · connect" into short tool
// names ("sandbox_create", "sandbox_discard", "project_list", "connect").
func expandAgentsToolList(raw string) map[string]bool {
	normalized := strings.Join(strings.Fields(raw), " ")
	normalized = strings.ReplaceAll(normalized, "/ ", "/")
	normalized = strings.ReplaceAll(normalized, " /", "/")

	found := make(map[string]bool)
	for _, entry := range strings.Split(normalized, "·") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		fields := strings.Fields(entry)
		if len(fields) == 1 {
			found[fields[0]] = true
			continue
		}
		group := fields[0]
		sub := strings.Join(fields[1:], "")
		for _, action := range strings.Split(sub, "/") {
			action = strings.TrimSpace(action)
			if action != "" {
				found[group+"_"+action] = true
			}
		}
	}
	return found
}

func TestDocsMCPToolCountInSync(t *testing.T) {
	want := len(toolHandlers)
	repoRoot := filepath.Join("..", "..")

	files := []string{
		"README.md",
		filepath.Join("docs", "CLI.md"),
		filepath.Join("docs", "AGENTS.md"),
	}

	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		matches := mcpToolCountRe.FindAllStringSubmatch(string(data), -1)
		var counts []int
		for _, m := range matches {
			if n, ok := parseCountToken(m[1]); ok {
				counts = append(counts, n)
			}
		}
		if len(counts) == 0 {
			t.Errorf("%s: no MCP tool count found (expected %d tools)", rel, want)
			continue
		}
		for _, got := range counts {
			if got != want {
				t.Errorf("%s reports %d tools, but toolHandlers registers %d", rel, got, want)
			}
		}
	}

	agentsBytes, err := os.ReadFile(filepath.Join(repoRoot, "docs", "AGENTS.md"))
	if err != nil {
		t.Fatalf("read docs/AGENTS.md: %v", err)
	}
	m := agentsListRe.FindStringSubmatch(string(agentsBytes))
	if m == nil {
		t.Fatalf("docs/AGENTS.md: could not find '<N> tools: ... .' summary sentence")
	}
	documented := expandAgentsToolList(m[2])

	var registered []string
	for name := range toolHandlers {
		registered = append(registered, strings.TrimPrefix(name, "argon_"))
	}
	sort.Strings(registered)

	for _, short := range registered {
		if !documented[short] {
			t.Errorf("docs/AGENTS.md MCP tool list is missing registered tool %q (argon_%s)", short, short)
		}
	}
}
