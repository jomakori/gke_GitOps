package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"gitopsctl/internal/boot"
	"gitopsctl/internal/chart"
	"gitopsctl/internal/check"
	"gitopsctl/internal/litellm"
	"gitopsctl/internal/mcp"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "boot":
		cmdBoot()
	case "install":
		cmdInstall(os.Args[2:])
	case "codegraph":
		cmdCodegraph(os.Args[2:])
	case "deps":
		cmdDeps(os.Args[2:])
	case "mcp":
		cmdMCP(os.Args[2:])
	case "chart":
		cmdChart(os.Args[2:])
	case "validate":
		cmdValidate(os.Args[2:])
	case "check":
		cmdCheck(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `gitopsctl — boot + MCP pre-warm/verification for the openagent umbrella

usage:
  gitopsctl boot [--manifest PATH]      run the gateway boot sequence (replaces boot.sh)
  gitopsctl install DEST                 copy this executable to DEST (initContainer seeding)
  gitopsctl codegraph index PATH [--manifest PATH]
                                           index one repository (init or sync)
  gitopsctl deps status                    report whether the system dependency set is installed
  gitopsctl deps install                   install it on demand (apt download cache on the PVC)
  gitopsctl chart templates [--dir PATH]   check every Helm template under PATH for unbalanced
                                           if/range/with/define/block actions (default PATH=.)
  gitopsctl validate litellm-config [--values PATH]
                                           check the openagent LiteLLM model list for per-model
                                           cache keys (default PATH=services/helm/openagent/values.yaml)
  gitopsctl check duplicate-keys [PATH|--root DIR]...
                                           fail on a mapping key repeated in one YAML block (default
                                           roots: services/helm, apps; charts/ and templates/ skipped)
  gitopsctl check values-reachability [CHART_DIR]...
                                           fail on values.yaml keys no dependency or template reads
                                           (default: every chart in the repo)
  gitopsctl check omo-chain-layers [--values PATH]
                                           fail on consecutive fallback hops in the same provider layer
  gitopsctl check workload-policy [--strict] PATH...
                                           resources/probes/PDB rules on rendered manifests (advisory
                                           unless --strict; annotate gitops.maklab/policy-exempt)
  gitopsctl check litellm-config --rendered FILE|- [--values PATH]
                                           validate the rendered LiteLLM ConfigMap (duplicate model
                                           names, bad params, dead port, fallbacks, router settings)
  gitopsctl mcp prewarm [--manifest PATH] [--parallel N]
                                           materialise npx/uvx package caches
  gitopsctl mcp verify [--manifest PATH] [--mode preflight|drift|validate] [--only NAME]...
                                           handshake MCP servers and certify tools
                                           (validate = static manifest policy lint, no network;
                                            drift = also runs each server's declared auth_probe)`)
}

func cmdBoot() {
	fs := flag.NewFlagSet("boot", flag.ExitOnError)
	manifest := fs.String("manifest", mcp.BootManifest, "rendered MCP manifest path")
	_ = fs.Parse(os.Args[2:])
	if err := boot.Run(*manifest); err != nil {
		log.Printf("boot: %v", err)
		os.Exit(1)
	}
}

// cmdInstall copies the running executable to a single destination path. It
// lets a scratch-based tools image seed a binary into an emptyDir from an
// initContainer, where no shell or cp exists.
func cmdInstall(args []string) {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		usage()
		os.Exit(2)
	}
	if err := install(fs.Arg(0)); err != nil {
		log.Printf("install: %v", err)
		os.Exit(1)
	}
}

func install(dest string) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if dir := filepath.Dir(dest); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}

	mode := os.FileMode(0o755)
	if info, err := in.Stat(); err == nil {
		mode = info.Mode().Perm()
	}
	return os.Chmod(dest, mode|0o111)
}

func cmdDeps(args []string) {
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	switch args[0] {
	case "status":
		if !boot.DepsPresent() {
			fmt.Println("deps: missing")
			os.Exit(1)
		}
		fmt.Println("deps: present")
	case "install":
		if err := boot.InstallDeps(); err != nil {
			log.Printf("deps install: %v", err)
			os.Exit(1)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func cmdCodegraph(args []string) {
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	switch args[0] {
	case "index":
		fs := flag.NewFlagSet("index", flag.ExitOnError)
		manifest := fs.String("manifest", mcp.BootManifest, "rendered MCP manifest path")
		_ = fs.Parse(manifestFlagFirst(args[1:]))
		if fs.NArg() != 1 {
			usage()
			os.Exit(2)
		}
		cmdCodegraphIndex(*manifest, fs.Arg(0))
	default:
		usage()
		os.Exit(2)
	}
}

// manifestFlagFirst moves --manifest ahead of PATH for the flag package.
func manifestFlagFirst(args []string) []string {
	flags := []string{}
	rest := []string{}
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--manifest" || arg == "-manifest":
			if i+1 < len(args) {
				flags = append(flags, arg, args[i+1])
				i++
			} else {
				flags = append(flags, arg)
			}
		case strings.HasPrefix(arg, "--manifest=") || strings.HasPrefix(arg, "-manifest="):
			flags = append(flags, arg)
		default:
			rest = append(rest, arg)
		}
	}
	return append(flags, rest...)
}

func cmdCodegraphIndex(manifest, path string) {
	servers, err := mcp.LoadManifest(manifest)
	if err != nil {
		log.Printf("codegraph: %v", err)
		os.Exit(1)
	}
	spec, cache := boot.CodegraphFrom(servers)
	if spec == "" {
		log.Printf("codegraph: no enabled codegraph server in %s", manifest)
		os.Exit(1)
	}
	verb, err := boot.IndexRepository(os.Environ(), spec, cache, path)
	if err != nil {
		log.Printf("codegraph %s: %v", verb, err)
		os.Exit(1)
	}
	if verb == "sync" {
		fmt.Printf("codegraph: already up to date: %s\n", path)
		return
	}
	fmt.Printf("codegraph: indexed: %s\n", path)
}

func cmdChart(args []string) {
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	switch args[0] {
	case "templates":
		fs := flag.NewFlagSet("templates", flag.ExitOnError)
		dir := fs.String("dir", ".", "chart directory to walk")
		_ = fs.Parse(args[1:])
		if fs.NArg() > 0 {
			log.Printf("chart templates: unexpected argument %q (use --dir)", fs.Arg(0))
			os.Exit(2)
		}
		os.Exit(chart.ExecuteTemplateBalance(*dir))
	default:
		usage()
		os.Exit(2)
	}
}

type multiFlag []string

// cmdCheck routes the repo gates that used to be separate Python/bash scripts.
func cmdCheck(args []string) {
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	switch args[0] {
	case "duplicate-keys":
		os.Exit(check.ExecuteDuplicateKeys(args[1:]))
	case "values-reachability":
		os.Exit(check.ExecuteValuesReachability(args[1:]))
	case "omo-chain-layers":
		os.Exit(check.ExecuteChains(args[1:]))
	case "workload-policy":
		os.Exit(check.ExecuteWorkloadPolicy(args[1:]))
	case "litellm-config":
		os.Exit(check.ExecuteLitellmConfig(args[1:]))
	default:
		usage()
		os.Exit(2)
	}
}

func cmdValidate(args []string) {
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	switch args[0] {
	case "litellm-config":
		fs := flag.NewFlagSet("litellm-config", flag.ExitOnError)
		values := fs.String("values", "services/helm/openagent/values.yaml", "chart values.yaml to check")
		_ = fs.Parse(args[1:])
		if fs.NArg() > 0 {
			log.Printf("validate litellm-config: unexpected argument %q (use --values)", fs.Arg(0))
			os.Exit(2)
		}
		os.Exit(litellm.Execute(*values))
	default:
		usage()
		os.Exit(2)
	}
}

func (m *multiFlag) String() string { return "" }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func cmdMCP(args []string) {
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	switch args[0] {
	case "prewarm":
		fs := flag.NewFlagSet("prewarm", flag.ExitOnError)
		manifest := fs.String("manifest", mcp.BootManifest, "rendered MCP manifest path")
		parallel := fs.Int("parallel", 4, "concurrent npm materialisations")
		_ = fs.Parse(args[1:])
		os.Exit(mcp.Prewarm(*manifest, *parallel))
	case "verify":
		fs := flag.NewFlagSet("verify", flag.ExitOnError)
		manifest := fs.String("manifest", mcp.DefaultManifest, "rendered MCP manifest path")
		mode := fs.String("mode", "preflight", "preflight, drift or validate")
		var only multiFlag
		fs.Var(&only, "only", "verify only this server (repeatable)")
		_ = fs.Parse(args[1:])
		if *mode != "preflight" && *mode != "drift" && *mode != "validate" {
			log.Printf("verify: unknown mode %q (want preflight|drift|validate)", *mode)
			os.Exit(2)
		}
		if *mode == "validate" {
			os.Exit(mcp.ExecuteValidate(*manifest))
		}
		os.Exit(mcp.Execute(*manifest, *mode, only))
	default:
		usage()
		os.Exit(2)
	}
}
