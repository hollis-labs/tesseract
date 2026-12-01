package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	hollisotel "github.com/hollis-labs/libs/core/util/otel"
	embedcontracts "github.com/hollis-labs/libs/llm/core/embedcontracts"
	llmcontracts "github.com/hollis-labs/libs/llm/core/llmcontracts"
	"github.com/hollis-labs/libs/llm/core/modelsdev"
	"github.com/hollis-labs/tesseract/internal/config"
	"github.com/hollis-labs/tesseract/internal/contextcli"
	"github.com/hollis-labs/tesseract/internal/contextpolicy"
	"github.com/hollis-labs/tesseract/internal/contextstore"
	"github.com/hollis-labs/tesseract/internal/credentials"
	llmanthropic "github.com/hollis-labs/tesseract/internal/llm/anthropic"
	llmopenai "github.com/hollis-labs/tesseract/internal/llm/openai"
	"github.com/hollis-labs/tesseract/internal/typeregistry"

	_ "modernc.org/sqlite"
)

const telemetryShutdownTimeout = 5 * time.Second

// version is the release identity stamped in at build time:
//
//	go build -ldflags "-X main.version=v0.9.0" ./cmd/tesseract
//
// It is deliberately empty by default. A literal here would rot the moment a
// release shipped without someone remembering to bump it — which is exactly
// what happened to the "0.9.0" hardcoded in the MCP handshake — so an
// unstamped build reports what the toolchain recorded instead. See
// buildVersion.
var version string

// buildVersion reports the binary's version.
//
// Three cases, in order of trustworthiness:
//
//   - stamped with -ldflags -X main.version=... — a release build, use it;
//   - installed with `go install .../tesseract@vX.Y.Z` — the module version
//     the toolchain recorded is the real tag;
//   - built from a checkout — the module version is "(devel)" and the identity
//     that matters is the VCS revision the toolchain embedded.
func buildVersion() string {
	if v := strings.TrimSpace(version); v != "" {
		return v
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
		return v
	}
	var revision string
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if revision == "" {
		// No VCS stamp: built from a tarball, or with -buildvcs=false.
		return "devel"
	}
	if len(revision) > 12 {
		revision = revision[:12]
	}
	if dirty {
		return "devel+" + revision + "-dirty"
	}
	return "devel+" + revision
}

// topLevelCommand is one entry in `tesseract --help`.
//
// The table is the single written-down list of top-level commands, and run()
// treats a name that is not in it as unknown. Before it existed there was no
// top-level help at all: a bare `tesseract` cold-booted the whole store and
// then printed a usage line for a binary called "context".
type topLevelCommand struct {
	// Name is the command as typed: `tesseract <Name>`.
	Name string
	// Summary is one line, lowercase, no trailing period.
	Summary string
	// Description is the paragraph `tesseract <Name> --help` opens with.
	Description string
	// FlagSet builds the command's real flagset. When it is set, `--help`
	// prints PrintDefaults() so the help and the parser cannot disagree.
	FlagSet func() *flag.FlagSet
	// Flags documents a command whose flagset is built in a file this one does
	// not own, so PrintDefaults is out of reach. Each entry is a
	// tab-separated "  -name arg\tdescription" row.
	// TestDocumentedFlagsMatchSource reads FlagsSource and fails when the flag
	// names defined there and the names documented here differ.
	Flags []string
	// FlagsSource is the file whose flag definitions Flags mirrors.
	FlagsSource string
	// Subcommands are the verbs the command dispatches on. SubcommandsSource
	// and SubcommandsFunc name the file and function whose dispatch switch
	// they mirror, for the same parity test.
	Subcommands       []string
	SubcommandsSource string
	SubcommandsFunc   string
}

// topLevelCommands returns every command `tesseract` dispatches, in the order
// `tesseract --help` lists them: the everyday ones first, then the one-shot
// maintenance operations.
func topLevelCommands() []topLevelCommand {
	return []topLevelCommand{
		{Name: "substrate", Summary: "run the Substrate host, identity CLI, or MCP adapter",
			Description: "Run the Substrate service with serve, mcp, identity, health, or migrate-from."},
		{
			Name:        "serve",
			Summary:     "serve the HTTP API and Streamable HTTP MCP on Substrate",
			Description: "Serves /v1/, /healthz and /mcp. Authentication and identity come from SUBSTRATE_CONFIG.",
			FlagSet:     func() *flag.FlagSet { fs, _ := hostedServeFlags(); return fs },
		},
		{
			Name:        "mcp",
			Summary:     "run the MCP adapter over stdio",
			Description: "Speaks the Model Context Protocol on stdin/stdout, for an agent runtime that\n  launches tesseract as an MCP server.",
			FlagSet:     func() *flag.FlagSet { fs, _ := hostedMCPFlags(); return fs },
		},
		{
			Name:        "context",
			Summary:     "read, write and maintain records (see below)",
			Description: "Every record and maintenance operation is a subcommand of `context`. Memory,\n  knowledge and event are NOT reachable from the CLI — they are written over MCP\n  (memory_write, knowledge_write, event_write) or over their matching HTTP routes\n  (POST /v1/memory/write, /v1/knowledge/write, /v1/event/write).",
		},
		{
			Name:        "path",
			Summary:     "print the resolved on-disk layout",
			Description: "Prints where this binary would read and write — the go-apppaths roots, the\n  active workspace, the database, config.yaml, records/ and queue.db. Resolves\n  without creating anything.",
		},
		{
			Name:              "plugin",
			Summary:           "list, install and manage plugins",
			Description:       "Manages the plugins discovered under ./plugins (or $TESSERACT_PLUGINS_DIR).",
			Subcommands:       []string{"list", "install", "uninstall", "disable", "enable"},
			SubcommandsSource: "../../internal/contextcli/plugin_cmd.go",
			SubcommandsFunc:   "RunPluginCmd",
		},
		{
			Name:        "workspace-retention",
			Summary:     "report or apply workspace retention candidates",
			Description: "Scans mutable workspace items without reading payloads or recording use. Reports\n  only unless -apply is given; apply also requires purge_enabled in config.yaml.",
			Flags: []string{
				"  -db path\tSQLite store to inspect (default: the resolved layout DB)",
				"  -apply\trecheck and purge eligible items",
				"  -json\temit JSON",
				"  -cursor item_id\tcontinue after the previous report's next_cursor",
				"  -limit n\tmaximum workspace items to scan",
				"  -item-id id\tspecific reported identity to recheck; repeatable, apply only",
			},
			FlagsSource: "workspace_retention.go",
		},
		{
			Name:        "backfill-embeddings",
			Summary:     "embed stored records that have no vector yet",
			Description: "Walks the store and embeds anything the recall index is missing. Requires an\n  embedding provider in config.yaml and its API key in the environment.",
			Flags: []string{
				"  -namespace ns\tonly backfill this namespace",
			},
			FlagsSource: "backfill.go",
		},
		{
			Name:    "novelty-fit-basis",
			Summary: "fit the frozen PCA-16 basis the second novelty series is measured in",
			Description: "One-shot, offline fit of a frozen projection over a stated snapshot of the\n" +
				"  embedded corpus. Scoring in the reduced space is Tesseract's extension, not the\n" +
				"  paper's method. A store without a basis records NULL in the projected columns;\n" +
				"  nothing fits one implicitly, and a running daemon picks a new one up only on\n" +
				"  restart.",
			Flags: []string{
				"  -model m\tembedding model to fit for (default: the configured model)",
				"  -snapshot-at t\tRFC3339 instant bounding the snapshot (default: now)",
				"  -replace\tfit a new basis even though one already exists",
			},
			FlagsSource: "noveltybasis.go",
		},
		{
			Name:        "migrate-namespaces",
			Summary:     "one-shot rewrite of legacy namespaces",
			Description: "Rewrites legacy namespaces into the current scheme, lifting repeated path\n  segments into project: tags. Plans only unless -apply is given.",
			Flags: []string{
				"  -db path\tSQLite store to migrate (default: the resolved layout DB)",
				"  -apply\twrite the changes instead of planning them",
				"  -json\temit the full plan as JSON instead of a summary",
				"  -project-threshold n\tmin occurrences before a segment is lifted as a project: tag",
			},
			FlagsSource: "migrate.go",
		},
		{
			Name:        "migrate-knowledge-kinds",
			Summary:     "one-shot normalization of knowledge facet kinds",
			Description: "Normalizes off-vocabulary knowledge facet_kind values in place. Plans only\n  unless -apply is given.",
			Flags: []string{
				"  -db path\tSQLite store to migrate (default: the resolved layout DB)",
				"  -apply\twrite the changes instead of planning them",
				"  -json\temit the full plan as JSON instead of a summary",
				"  -expect-rows n\trefuse to apply unless the fresh plan has exactly n rows",
				"  -expect-digest d\trefuse to apply unless the fresh plan digests to d",
			},
			FlagsSource: "migrate_kinds.go",
		},
		{
			Name:        "migrate-corpus",
			Summary:     "bulk runner for N6 corpus namespace and domain migration",
			Description: "Applies the finalized N6 classification mapping across the corpus, renaming\n  same-domain namespaces and promoting cross-domain records (session-close,\n  handoff, boot-prompt). Dry-run by default; pass -apply to execute.",
			Flags: []string{
				"  -apply\tcommit the plan instead of planning it",
				"  -db path\tpath to the SQLite store to migrate (required)",
				"  -json\temit the full plan and diff as JSON",
				"  -verbose\temit detailed per-namespace migration progress",
			},
			FlagsSource: "migrate_corpus.go",
		},
		{
			Name:        "classify-backlog",
			Summary:     "classify and apply user/chrispian/memory backlog and event reasoning records",
			Description: "Inspects and classifies historical agent-authored records in\n  user/chrispian/memory/* and user/chrispian/event/reasoning according to the\n  4-tier signal precedence. Plans only unless -apply is given.",
			Flags: []string{
				"  -db path\tpath to the SQLite store to inspect (required)",
				"  -apply\tapply classified renames to the database",
				"  -json\temit the full report as JSON",
				"  -verbose\temit detailed per-record classification output",
			},
			FlagsSource: "classify_backlog.go",
		},
		{
			Name:        "verify-pointers",
			Summary:     "resolve knowledge pointers and record what was found",
			Description: "Resolves the pointers on knowledge records and writes what it saw to the\n  verification log. Plans only unless -apply is given.",
			Flags: []string{
				"  -db path\tSQLite store to verify against (default: the resolved layout DB)",
				"  -apply\trecord the observations instead of planning them",
				"  -json\temit the full plan as JSON instead of a summary",
				"  -scope heads|all\tcurrent heads only, or every knowledge revision",
				"  -schemes list\tpointer schemes to resolve",
				"  -recheck-after d\tskip pointers verified more recently than this",
				"  -timeout d\tper-pointer HTTP timeout",
				"  -concurrency n\thow many pointers to resolve at once",
				"  -expect-rows n\trefuse to apply unless the fresh plan has exactly n rows",
				"  -expect-digest d\trefuse to apply unless the fresh plan digests to d",
			},
			FlagsSource: "verify_pointers.go",
		},
		{
			Name:        "promote-record",
			Summary:     "one-shot record promotion between any two storage domains",
			Description: "Promotes a record from any domain (workspace, memory, knowledge, event) to\n  any target domain. Plans only unless -apply is given. Requires explicit --db.",
			Flags: []string{
				"  -db path\tSQLite store to operate on (required)",
				"  -source-domain domain\tsource domain: workspace, memory, knowledge, event",
				"  -source-item-id id\tsource item ID",
				"  -source-version-token token\tsource version token or revision ID",
				"  -target-domain domain\ttarget domain: workspace, memory, knowledge, event",
				"  -target-namespace ns\ttarget namespace",
				"  -target-key key\ttarget key",
				"  -target-item-id id\texisting target item ID to update",
				"  -expected-target-revision-id rev\texpected revision ID for existing target item",
				"  -expected-target-version-token token\texpected version token for existing target workspace item",
				"  -actor name\tactor requesting and applying the promotion",
				"  -reason text\treason for promotion",
				"  -target-author-agent-id id\tauthor agent ID for target record",
				"  -target-author-version ver\tauthor agent version for target record",
				"  -target-session-id id\tauthor session ID for target record",
				"  -target-status status\tstatus for target record (e.g. canonical, draft)",
				"  -target-trigger trigger\ttrigger for target record (e.g. promotion, manual)",
				"  -target-derived-from src\tderived_from for target record (e.g. project, reference)",
				"  -target-confidence num\tconfidence score for target record",
				"  -target-ttl-seconds n\ttime-to-live in seconds for target record",
				"  -target-data-schema-hash hash\tdata schema hash for target record",
				"  -target-workstream-id id\tworkstream ID for target record",
				"  -target-kind kind\tfacet kind for knowledge target",
				"  -target-source src\tfacet source for knowledge target",
				"  -target-pointer-scheme scheme\tfacet pointer scheme for knowledge target",
				"  -target-pointer-locator locator\tfacet pointer locator for knowledge target",
				"  -apply\tapply the promotion instead of planning it",
				"  -json\temit the receipt or plan as JSON",
			},
			FlagsSource: "promote_record.go",
		},
	}
}

// lookupTopLevelCommand finds a command by name.
func lookupTopLevelCommand(name string) (topLevelCommand, bool) {
	for _, cmd := range topLevelCommands() {
		if cmd.Name == name {
			return cmd, true
		}
	}
	return topLevelCommand{}, false
}

// isHelpToken reports whether an argument turns a command line into a question.
func isHelpToken(arg string) bool {
	switch arg {
	case "-h", "-help", "--help":
		return true
	}
	return false
}

// wantsHelp reports whether the arguments after a command name ask for help.
// The bare word "help" counts only in the first position, so a positional
// argument that happens to be "help" is still a value; "--" ends the scan for
// the same reason.
func wantsHelp(args []string) bool {
	for i, a := range args {
		if a == "--" {
			return false
		}
		if isHelpToken(a) || (i == 0 && a == "help") {
			return true
		}
	}
	return false
}

// printUsage prints the top-level help.
func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, "tesseract — local-first content memory service\n\n")
	_, _ = fmt.Fprint(w, "usage:\n  tesseract <command> [flags]\n  tesseract context <subcommand> [flags]\n\ncommands:\n")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, cmd := range topLevelCommands() {
		_, _ = fmt.Fprintf(tw, "  %s\t%s\n", cmd.Name, cmd.Summary)
	}
	_, _ = fmt.Fprintf(tw, "  help\tprint this help\n")
	_, _ = fmt.Fprintf(tw, "  version\tprint the version\n")
	_ = tw.Flush()
	_, _ = fmt.Fprint(w, "\nEvery record and maintenance operation is a `context` subcommand —\n"+
		"`tesseract put ...` is not a command, `tesseract context put ...` is.\n\n"+
		"Memory, knowledge and event are NOT reachable from this CLI. They live in a\n"+
		"different store than `context` records, so `context put` refuses to open a NEW\n"+
		"entry in their namespaces rather than writing somewhere recall cannot see.\n"+
		"(Records already there keep taking revisions, so they can still be deprecated.)\n"+
		"Write them over MCP (memory_write, knowledge_write, event_write) or over their\n"+
		"matching HTTP routes (POST /v1/memory/write and peers).\n"+
		"\ncontext subcommands:\n")
	contextcli.WriteCommands(w)
	_, _ = fmt.Fprint(w, "\nrun `tesseract <command> --help` for that command's flags.\n")
}

// printCommandHelp prints one command's own help.
func printCommandHelp(w io.Writer, cmd topLevelCommand) {
	usage := "usage: tesseract " + cmd.Name
	if len(cmd.Subcommands) > 0 {
		usage += " <" + strings.Join(cmd.Subcommands, "|") + ">"
	}
	if cmd.FlagSet != nil || len(cmd.Flags) > 0 {
		usage += " [flags]"
	}
	_, _ = fmt.Fprintf(w, "%s\n\n  %s\n", usage, cmd.Description)

	switch {
	case cmd.FlagSet != nil:
		_, _ = fmt.Fprint(w, "\nflags:\n")
		fs := cmd.FlagSet()
		fs.SetOutput(w)
		fs.PrintDefaults()
	case len(cmd.Flags) > 0:
		_, _ = fmt.Fprint(w, "\nflags:\n")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, f := range cmd.Flags {
			_, _ = fmt.Fprintln(tw, f)
		}
		_ = tw.Flush()
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// run dispatches the command line in two phases.
//
// Phase 1 answers questions about the binary — help, version, `path`, a
// command's flags, and an unrecognized command. None of it may write.
//
// Phase 2 is the cold boot: OTel, layout resolution (which materializes the
// XDG directories), config load, and contextstore.Open (which creates the
// records and index directories, the SQLite database, and runs every
// migration). It happens only once a command that needs a store is known.
//
// The split is the point. run() used to boot before it looked at the
// arguments, so a bare `tesseract` — the most natural first invocation there
// is — created the entire data layout and a database as a side effect, then
// failed with a usage line naming a binary called "context".
func run(ctx context.Context, args []string, stdout, stderr *os.File) int {
	cmd := ""
	var rest []string
	if len(args) > 0 {
		cmd = args[0]
		rest = args[1:]
	}

	switch cmd {
	case "", "help", "-h", "-help", "--help":
		printUsage(stdout)
		return 0
	case "version", "-version", "--version":
		_, _ = fmt.Fprintf(stdout, "tesseract %s\n", buildVersion())
		return 0
	}

	command, known := lookupTopLevelCommand(cmd)
	if !known {
		_, _ = fmt.Fprintf(stderr, "error: unknown command %q\n", cmd)
		_, _ = fmt.Fprintln(stderr, "run `tesseract --help` for the list of commands")
		return 1
	}

	if cmd == "context" {
		if len(rest) > 0 && rest[0] == "token" {
			_, _ = fmt.Fprintln(stderr, "error: legacy token administration is retired; use tesseract substrate identity")
			return 1
		}
		// contextcli answers its own help, down to an individual subcommand's
		// flags, and does it without a store for the same reason as above.
		if code, handled := contextcli.Help(ctx, stdout, stderr, rest); handled {
			return code
		}
	} else if wantsHelp(rest) {
		printCommandHelp(stdout, command)
		return 0
	}

	switch cmd {
	case "serve", "mcp":
		return runSubstrate(ctx, args, stdout, stderr)
	case "substrate":
		if len(rest) == 0 {
			printCommandHelp(stdout, command)
			return 0
		}
		return runSubstrate(ctx, rest, stdout, stderr)
	}

	// `path` introspects the resolved layout without materializing directories
	// or opening the store — dispatch it before layout resolution.
	if cmd == "path" {
		return runPath(stdout, stderr)
	}

	// `plugin` works on the plugins directory alone. It takes no store, so it
	// no longer opens one on the way past.
	if cmd == "plugin" {
		return contextcli.RunPluginCmd(rest, stdout, stderr)
	}

	// ---- Phase 2: the cold boot. ----

	shutdown, err := hollisotel.Init(ctx, hollisotel.WithServiceName("tesseract"))
	if err != nil {
		log.Printf("warning: OTel init failed: %v", err)
	} else {
		defer func() {
			if shutdownErr := shutdownTelemetry(shutdown, telemetryShutdownTimeout); shutdownErr != nil {
				log.Printf("warning: OTel shutdown failed: %v", shutdownErr)
			}
		}()
	}

	layout, err := config.ResolveLayout()
	if err != nil {
		_, _ = stderr.WriteString("error: resolve layout: " + err.Error() + "\n")
		return 1
	}

	// The one-shot data operations open the DB file directly (potentially a
	// copy) and intentionally bypass contextstore.Open, so a run against a
	// temp copy doesn't materialize workspace layout state on it and a dry run
	// holds a read-only handle and nothing else.
	switch cmd {
	case "migrate-namespaces":
		return runMigrateNamespaces(ctx, layout.MainDB(), rest, stdout, stderr)
	case "migrate-knowledge-kinds":
		return runMigrateKnowledgeKinds(ctx, layout.MainDB(), rest, stdout, stderr)
	case "verify-pointers":
		return runVerifyPointers(ctx, layout.MainDB(), rest, stdout, stderr)
	case "promote-record":
		return runPromoteRecord(contextstore.AsOperatorCLI(ctx), "", rest, stdout, stderr)
	case "migrate-corpus":
		return runMigrateCorpus(ctx, "", rest, stdout, stderr)
	case "classify-backlog":
		return runClassifyBacklog(ctx, rest, stdout, stderr)
	}

	tesseractCfg, cfgErr := config.Load(filepath.Join(layout.ConfigDir(), "config.yaml"))
	if cfgErr != nil {
		if errors.Is(cfgErr, config.ErrWorkspaceRetentionConfig) {
			_, _ = stderr.WriteString("error: " + cfgErr.Error() + "\n")
			return 1
		}
		log.Printf("warning: config load failed: %v (using defaults)", cfgErr)
		tesseractCfg = config.Defaults()
	}
	if cmd == "workspace-retention" {
		return runWorkspaceRetention(ctx, layout.MainDB(), tesseractCfg, rest, stdout, stderr)
	}

	if regErr := loadTypeRegistry(filepath.Join(layout.ConfigDir(), "types.yaml")); regErr != nil {
		_, _ = stderr.WriteString("error: " + regErr.Error() + "\n")
		return 1
	}

	store, err := contextstore.Open(ctx, contextstore.Config{
		RootDir:    layout.DataDir(),
		RecordsDir: filepath.Join(layout.StateDir(), "records"),
		DBPath:     layout.MainDB(),
	})
	if err != nil {
		_, _ = stderr.WriteString("error: " + err.Error() + "\n")
		return 1
	}
	defer store.Close()

	switch cmd {
	case "backfill-embeddings":
		return runBackfill(ctx, store, tesseractCfg, rest, stdout, stderr)
	case "novelty-fit-basis":
		return runNoveltyFitBasis(ctx, store, tesseractCfg, rest, stdout, stderr)
	}

	cli := &contextcli.CLI{
		Store:  store,
		Policy: contextpolicy.New(),
		Stdout: stdout,
		Stderr: stderr,
	}
	return cli.Run(ctx, args)
}

// shutdownTelemetry gives exporters a bounded opportunity to flush after the
// process context has been canceled. Passing the signal context through would
// make every normal Ctrl-C shutdown fail immediately with context.Canceled.
func shutdownTelemetry(shutdown func(context.Context) error, timeout time.Duration) error {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return shutdown(shutdownCtx)
}

var secretResolver credentials.Resolver = credentials.New()

// createSynthesisProvider builds the LLM Provider used by /v1/synthesis/ask.
// Returns nil (and the route degrades to 503) when:
//   - no synthesis.provider is configured
//   - the provider name is unsupported
//   - the provider's default API key reference is absent (an explicitly
//     configured api_key_ref that cannot be resolved is an error, not a 503)
//
// Supported providers: openai (openai-go SDK), anthropic (anthropic-sdk-go).
// Other vendors are not wired in this binary; consumers can inject their
// own llmcontracts.Provider implementation by mutating srv.SynthesisProvider
// before serve.
func createSynthesisProvider(cfg config.Config, stderr *os.File) (llmcontracts.Provider, error) {
	name := strings.ToLower(strings.TrimSpace(cfg.Synthesis.Provider))
	if name == "" {
		return nil, nil
	}
	if name != "openai" && name != "anthropic" {
		_, _ = stderr.WriteString("warning: synthesis.provider=" + name + " is not supported — /v1/synthesis/ask disabled\n")
		return nil, nil
	}
	key, err := credentials.ProviderKey(context.Background(), secretResolver, name, cfg.Synthesis.APIKeyRef)
	if err != nil {
		return nil, fmt.Errorf("synthesis.provider=%s: %w", name, err)
	}
	if key == "" {
		ref, _ := credentials.ProviderRef(name, cfg.Synthesis.APIKeyRef)
		_, _ = stderr.WriteString("warning: synthesis.provider=" + name + " but " + ref + " is not set — /v1/synthesis/ask disabled\n")
		return nil, nil
	}
	switch name {
	case "openai":
		return llmopenai.New(key), nil
	default:
		return llmanthropic.New(key), nil
	}
}

// createModelsDevClient builds the go-modelsdev cache used to look up
// per-model pricing for synthesis cost reporting. Returns nil if the initial
// refresh fails (the route still works, cost fields just stay null).
func createModelsDevClient(ctx context.Context, stderr *os.File) *modelsdev.Client {
	c := modelsdev.New()
	if err := c.Refresh(ctx); err != nil {
		_, _ = stderr.WriteString("warning: go-modelsdev refresh failed (" + err.Error() + ") — synthesis cost reporting disabled\n")
		return nil
	}
	c.StartRefresher(ctx)
	return c
}

// createEmbedder builds an embedcontracts.Embedder from config. Returns
// (nil, nil) when the provider is unsupported or the provider's default key
// reference is absent (BM25-only recall). A configured api_key_ref that cannot
// be resolved is an error: Tesseract refuses to start rather than silently
// degrade. Currently only "openai" is supported.
func createEmbedder(cfg config.Config) (embedcontracts.Embedder, error) {
	if strings.ToLower(strings.TrimSpace(cfg.Embedding.Provider)) != "openai" {
		return nil, nil
	}
	key, err := credentials.ProviderKey(context.Background(), secretResolver, "openai", cfg.Embedding.APIKeyRef)
	if err != nil {
		return nil, fmt.Errorf("embedding.provider=openai: %w", err)
	}
	if key == "" {
		log.Printf("warning: embedding.provider=openai but %s is not set — embedding disabled, falling back to BM25-only recall", credentials.DefaultOpenAIRef)
		return nil, nil
	}
	return llmopenai.New(key), nil
}

// loadTypeRegistry installs the process type registry from types.yaml, if the
// file exists.
//
// Absent is normal and means "run the shipped vocabularies" — a fresh install
// has no file and needs none, and the defaults in internal/typeregistry are
// what governance signed off on.
//
// MALFORMED IS FATAL, and that is deliberately harsher than config.Load two
// lines above, which warns and falls back. The asymmetry is the mitigation for
// what CW-20260909-0034 gave up: enforcement authority now lives in a file a
// bad edit can change without a compile ([[config_is_policy_code_is_engine]]).
//
// A typo in config.yaml costs a payload_mode. A typo here means the process
// enforces a DIFFERENT VOCABULARY than the operator declared — silently
// widening what can be written, or narrowing it. Refusing to start is
// recoverable in the time it takes to fix or delete the file; writing rows
// under a vocabulary nobody chose is not.
func loadTypeRegistry(path string) error {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("type registry: %w", err)
	}
	r := typeregistry.NewRegistry()
	if err := r.LoadFromFile(path); err != nil {
		return fmt.Errorf("type registry: %w", err)
	}
	typeregistry.Install(r)
	return nil
}
