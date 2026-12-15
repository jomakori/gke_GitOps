package check

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// A hop is only a fallback when it can fail independently of the hop before it.
// Two aliases served by the same key/quota/proxy are one failure domain: a Claude
// Max outage kills claude-sonnet-5 and claude-haiku-4-5 together, and the Go
// plan's weekly cap 429s every Go model at once, so `sonnet -> haiku` or
// `go -> mimo` buy a round-trip and nothing else.
type layerRule struct {
	kind    string // "suffix" or "prefix"
	pattern string
	layer   string
}

// layerRules is the single place an alias is mapped to its provider layer.
// Evaluated top to bottom, first match wins, `litellm/` stripped first. Aliases
// with no match get their own layer named after the alias, which keeps a
// genuinely unknown provider distinct instead of silently collapsing it.
var layerRules = []layerRule{
	{"suffix", "-direct", "deepseek-direct"},
	{"suffix", "-go", "opencode-go"},
	{"prefix", "claude-", "claude-proxy"},
	{"prefix", "mimo-", "opencode-go"},
	{"prefix", "kimi-", "kilo"},
	{"prefix", "bytedance-", "kilo"},
	{"prefix", "byteplus-coding/", "kilo"},
	{"prefix", "glm-", "kilo"},
	{"prefix", "minimax-", "kilo"},
	{"prefix", "qwen", "kilo"},
	{"prefix", "gemini-", "kilo"},
	{"prefix", "gpt-", "kilo"},
}

// guardedCollections are the omo.settings subtrees carrying fallback ladders.
var guardedCollections = []string{"chains", "categories"}

const defaultChainValues = "services/helm/openagent/values/hermes-config.yaml"

// LayerOf maps a chain alias to its provider layer.
func LayerOf(alias string) string {
	name := strings.TrimSpace(alias)
	name = strings.TrimPrefix(name, "litellm/")
	for _, rule := range layerRules {
		if rule.kind == "suffix" && strings.HasSuffix(name, rule.pattern) {
			return rule.layer
		}
		if rule.kind == "prefix" && strings.HasPrefix(name, rule.pattern) {
			return rule.layer
		}
	}
	return name
}

// Ladder is one fallback ladder: a chain or category name and its ordered hops.
type Ladder struct {
	Collection string
	Name       string
	Aliases    []string
}

// readLadders walks the omo plugin settings. The YAML is parsed, not scanned by
// indentation, so anchors and flow style cannot skew the guard.
func readLadders(text string) ([]Ladder, error) {
	var doc map[string]any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, err
	}
	settings := digMap(doc, "hermes-agent", "config", "plugins", "entries", "omo", "settings")
	if settings == nil {
		return nil, nil
	}
	ladders := []Ladder{}
	for _, collection := range guardedCollections {
		block, ok := settings[collection].(map[string]any)
		if !ok {
			continue
		}
		names := make([]string, 0, len(block))
		for name := range block {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			raw, ok := block[name].([]any)
			if !ok {
				continue
			}
			aliases := make([]string, 0, len(raw))
			for _, item := range raw {
				if s, ok := item.(string); ok {
					aliases = append(aliases, s)
				}
			}
			ladders = append(ladders, Ladder{Collection: collection, Name: name, Aliases: aliases})
		}
	}
	return ladders, nil
}

// dig walks nested mappings by key.
func dig(node any, keys ...string) map[string]any {
	current, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	for _, key := range keys {
		next, ok := current[key].(map[string]any)
		if !ok {
			return nil
		}
		current = next
	}
	return current
}

// MinChainLayers is the floor every ladder must clear. Two rungs is one retry,
// not a fallback: when the shared Claude window and the direct DeepSeek balance
// refuse on the same afternoon (500 on the quota, 402 on the balance) a two-hop
// ladder has nothing left, and the turn dies while a healthy Go lane sits
// configured and unreached. Three layers leave two independent accounts behind
// any single refusal.
const MinChainLayers = 3

// LayersOf is a ladder's provider layers in walk order, each counted once.
// Counting distinct layers rather than hops is the point: `sonnet -> haiku -> go`
// is three hops but two layers, because the Claude proxy serves both.
func LayersOf(aliases []string) []string {
	seen := map[string]bool{}
	layers := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		layer := LayerOf(alias)
		if seen[layer] {
			continue
		}
		seen[layer] = true
		layers = append(layers, layer)
	}
	return layers
}

// FindShortLadders returns ladders that cannot walk three distinct layers.
func FindShortLadders(ladders []Ladder) []string {
	out := []string{}
	for _, ladder := range ladders {
		layers := LayersOf(ladder.Aliases)
		if len(layers) >= MinChainLayers {
			continue
		}
		out = append(out, fmt.Sprintf("%s.%s: %d distinct layer(s) [%s], needs %d: %d more provider(s) that do not share a key, quota or proxy",
			ladder.Collection, ladder.Name, len(layers), strings.Join(layers, " -> "), MinChainLayers, MinChainLayers-len(layers)))
	}
	return out
}

// Ladder shape: the credit-free direct key is the last resort, so it closes
// every ladder and never leads one, and a subscription lane that can still
// answer (the Claude proxy or the Go plan) holds one of the first two rungs — a
// local lane may lead when one of these sits right behind it. A ladder that
// opens on direct spends its first refusal on the key that is guaranteed to
// refuse when the balance is dry, then reaches the lane that was healthy all
// along — which is what `quick`, `explore` and `librarian` did.
var (
	HeadLayers = []string{"claude-proxy", "opencode-go"}
	TailLayer  = "deepseek-direct"
)

// FindMisorderedLadders returns ladders whose shape breaks the rule above.
func FindMisorderedLadders(ladders []Ladder) []string {
	out := []string{}
	heads := strings.Join(HeadLayers, " or ")
	for _, ladder := range ladders {
		layers := LayersOf(ladder.Aliases)
		if len(layers) == 0 {
			continue
		}
		where := ladder.Collection + "." + ladder.Name
		switch {
		case layers[0] == TailLayer:
			out = append(out, fmt.Sprintf("%s: opens on %s — the last resort closes the ladder, it never leads", where, TailLayer))
		case layers[len(layers)-1] != TailLayer:
			out = append(out, fmt.Sprintf("%s: ends on %s — every ladder closes on %s", where, layers[len(layers)-1], TailLayer))
		case !hasHeadLayer(layers):
			out = append(out, fmt.Sprintf("%s: starts [%s] — a subscription lane (%s) must hold the first or second rung", where, layers[0], heads))
		}
	}
	return out
}

func hasHeadLayer(layers []string) bool {
	for _, layer := range layers[:min(2, len(layers))] {
		for _, head := range HeadLayers {
			if layer == head {
				return true
			}
		}
	}
	return false
}

// FindChainViolations returns consecutive hops that share a provider layer.
func FindChainViolations(ladders []Ladder) []string {
	out := []string{}
	for _, ladder := range ladders {
		for i := 0; i+1 < len(ladder.Aliases); i++ {
			a, b := ladder.Aliases[i], ladder.Aliases[i+1]
			layerA, layerB := LayerOf(a), LayerOf(b)
			if layerA == layerB {
				out = append(out, fmt.Sprintf("%s.%s: %s -> %s (%s -> %s, same provider layer)",
					ladder.Collection, ladder.Name, a, b, layerA, layerB))
			}
		}
	}
	return out
}

// ExecuteChains is the `check omo-chain-layers` entry point.
func ExecuteChains(args []string) int {
	path := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--values" || args[i] == "-values":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "check omo-chain-layers: --values needs a path")
				return 2
			}
			path = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--values=") || strings.HasPrefix(args[i], "-values="):
			_, path, _ = strings.Cut(args[i], "=")
		}
	}
	if path == "" {
		root, err := RepoRoot()
		if err != nil {
			fmt.Fprintf(os.Stderr, "FAIL: %v\n", err)
			return 2
		}
		path = filepath.Join(root, defaultChainValues)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: cannot read %s: %v\n", path, err)
		return 2
	}
	ladders, err := readLadders(string(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "FAIL: cannot parse %s: %v\n", path, err)
		return 2
	}
	if len(ladders) == 0 {
		// A silent pass here is the dangerous outcome: the block moved or was
		// renamed and the guard is inspecting nothing.
		fmt.Fprintf(os.Stderr, "FAIL: no omo settings chains/categories found in %s — the guard is inspecting nothing\n", path)
		return 2
	}
	if short := FindShortLadders(ladders); len(short) > 0 {
		for _, s := range short {
			fmt.Fprintf(os.Stderr, "FAIL %s\n", s)
		}
		fmt.Fprintf(os.Stderr, "%d ladder(s) below the %d-layer floor across %d chain(s) in %s\n",
			len(short), MinChainLayers, len(ladders), path)
		return 1
	}
	if misordered := FindMisorderedLadders(ladders); len(misordered) > 0 {
		for _, m := range misordered {
			fmt.Fprintf(os.Stderr, "FAIL %s\n", m)
		}
		fmt.Fprintf(os.Stderr, "%d ladder(s) in the wrong order across %d chain(s) in %s\n",
			len(misordered), len(ladders), path)
		return 1
	}
	if violations := FindChainViolations(ladders); len(violations) > 0 {
		for _, v := range violations {
			fmt.Fprintf(os.Stderr, "FAIL %s\n", v)
		}
		fmt.Fprintf(os.Stderr, "%d consecutive same-layer hop pair(s) across %d chain(s) in %s\n",
			len(violations), len(ladders), path)
		return 1
	}
	hops := 0
	for _, ladder := range ladders {
		hops += len(ladder.Aliases)
	}
	fmt.Printf("OK: %d chains, %d hops — every ladder walks at least %d distinct provider layers, no two consecutive hops share one, a subscription lane holds one of the first two rungs and the direct key closes\n",
		len(ladders), hops, MinChainLayers)
	return 0
}
