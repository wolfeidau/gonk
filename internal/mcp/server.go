package mcp

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wolfeidau/gonk/internal/discover"
	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/manifest"
	"github.com/wolfeidau/gonk/internal/validate"
)

// Options configures the read-only gonk MCP server.
type Options struct {
	Dir     string
	Version string
	Logger  *slog.Logger
}

// GraphInput configures the gonk_graph tool.
type GraphInput struct {
	App             string `json:"app,omitempty" jsonschema:"Optional app name to filter discovered apps and steps"`
	IncludeDisabled *bool  `json:"include_disabled,omitempty" jsonschema:"Include steps disabled by gonk.yaml (defaults to true)"`
}

// GraphStep describes a discovered or manifest-defined step with resolved effective inputs.
type GraphStep struct {
	Key             string            `json:"key"`
	Label           string            `json:"label,omitempty"`
	App             string            `json:"app,omitempty"`
	Group           string            `json:"group,omitempty"`
	Dir             string            `json:"dir,omitempty"`
	Command         string            `json:"command"`
	Env             map[string]string `json:"env,omitempty"`
	DependsOn       []string          `json:"depends_on,omitempty"`
	AlwaysRun       bool              `json:"always_run,omitempty"`
	Disabled        bool              `json:"disabled,omitempty"`
	Source          string            `json:"source,omitempty"`
	EffectiveInputs graph.Inputs      `json:"effective_inputs,omitzero"`
}

// GraphOutput is the structured result returned by gonk_graph.
type GraphOutput struct {
	Apps           []*graph.App       `json:"apps"`
	OmittedApps    []graph.OmittedApp `json:"omitted_apps,omitempty"`
	GlobalInputs   []string           `json:"global_inputs,omitempty"`
	GlobalExcludes []string           `json:"global_excludes,omitempty"`
	Groups         []*graph.Group     `json:"groups,omitempty"`
	Steps          []GraphStep        `json:"steps"`
}

// PlanInput configures the gonk_plan tool.
type PlanInput struct {
	Mode string   `json:"mode,omitempty" jsonschema:"Diff mode: local (default, committed plus working tree) or ci (committed only)"`
	Base string   `json:"base,omitempty" jsonschema:"Explicit git base ref to diff against (for example origin/main)"`
	All  bool     `json:"all,omitempty" jsonschema:"Select all enabled steps regardless of git diff"`
	Only []string `json:"only,omitempty" jsonschema:"Limit selection to specific app names or step keys"`
}

// SimulateInput configures the gonk_simulate tool.
type SimulateInput struct {
	ChangedPaths []string `json:"changed_paths" jsonschema:"Non-empty list of repo-relative file paths to simulate as changed"`
	Only         []string `json:"only,omitempty" jsonschema:"Limit selection to specific app names or step keys"`
}

// ValidateInput configures the gonk_validate tool.
type ValidateInput struct {
	Strict bool `json:"strict,omitempty" jsonschema:"Treat warnings such as unmatched globs as validation failures"`
}

type handler struct {
	dir    string
	logger *slog.Logger
}

// NewServer constructs a read-only MCP server exposing gonk_graph, gonk_plan,
// and gonk_simulate scoped to opts.Dir.
func NewServer(opts Options) *sdkmcp.Server {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	dir := cmp.Or(opts.Dir, ".")
	version := cmp.Or(opts.Version, "dev")

	h := &handler{
		dir:    dir,
		logger: logger,
	}

	server := sdkmcp.NewServer(
		&sdkmcp.Implementation{
			Name:    "gonk",
			Version: version,
		},
		&sdkmcp.ServerOptions{
			Instructions: "Read-only inspection of the gonk task graph, watched inputs, current git plan, and simulated path impact.",
			Logger:       logger,
		},
	)

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "gonk_graph",
		Description: "Inspect discovered apps, traced local dependencies, global inputs/excludes, groups, and steps with effective watched inputs. Does not invoke git.",
		Annotations: readOnlyAnnotations("Inspect gonk task graph"),
	}, h.handleGraph)

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "gonk_plan",
		Description: "Resolve the current repository diff against the gonk task graph without fetching remotes or executing commands.",
		Annotations: readOnlyAnnotations("Resolve current gonk plan"),
	}, h.handlePlan)

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "gonk_simulate",
		Description: "Simulate which gonk steps would run or be omitted if specific repo-relative paths changed, without modifying files or invoking git.",
		Annotations: readOnlyAnnotations("Simulate changed paths in gonk"),
	}, h.handleSimulate)

	sdkmcp.AddTool(server, &sdkmcp.Tool{
		Name:        "gonk_validate",
		Description: "Statically validate gonk.yaml manifests, step dependencies, input globs against repository files, and Buildkite cache plugin references without running steps.",
		Annotations: readOnlyAnnotations("Validate gonk configuration"),
	}, h.handleValidate)

	return server
}

// ServeStdio runs the read-only MCP server over standard input and output until ctx is cancelled or the client disconnects.
func ServeStdio(ctx context.Context, opts Options) error {
	return NewServer(opts).Run(ctx, &sdkmcp.StdioTransport{})
}

func readOnlyAnnotations(title string) *sdkmcp.ToolAnnotations {
	destructive := false
	openWorld := false
	return &sdkmcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: &destructive,
		IdempotentHint:  true,
		OpenWorldHint:   &openWorld,
	}
}

func (h *handler) loadGraph(ctx context.Context) (*graph.Graph, error) {
	g, err := discover.Discover(ctx, h.dir, h.logger)
	if err != nil {
		return nil, fmt.Errorf("discovery failed: %w", err)
	}
	if err := manifest.Apply(ctx, h.dir, g, h.logger); err != nil {
		return nil, fmt.Errorf("manifest error: %w", err)
	}
	return g, nil
}

func (h *handler) handleGraph(ctx context.Context, _ *sdkmcp.CallToolRequest, input GraphInput) (*sdkmcp.CallToolResult, GraphOutput, error) {
	g, err := h.loadGraph(ctx)
	if err != nil {
		return nil, GraphOutput{}, err
	}

	includeDisabled := true
	if input.IncludeDisabled != nil {
		includeDisabled = *input.IncludeDisabled
	}

	apps := make([]*graph.App, 0, len(g.Apps))
	if input.App != "" {
		for _, a := range g.Apps {
			if a.Name == input.App {
				apps = append(apps, a)
			}
		}
		if len(apps) == 0 {
			return nil, GraphOutput{}, fmt.Errorf("unknown app %q", input.App)
		}
	} else {
		apps = append(apps, g.Apps...)
	}

	usedGroups := make(map[string]struct{})
	steps := make([]GraphStep, 0, len(g.Steps))
	for _, s := range g.Steps {
		if input.App != "" && s.App != input.App {
			continue
		}
		if !includeDisabled && s.Disabled {
			continue
		}
		if s.Group != "" {
			usedGroups[s.Group] = struct{}{}
		}
		steps = append(steps, GraphStep{
			Key:             s.Key,
			Label:           s.Label,
			App:             s.App,
			Group:           s.Group,
			Dir:             s.Dir,
			Command:         s.Command,
			Env:             s.Env,
			DependsOn:       slices.Clone(s.DependsOn),
			AlwaysRun:       s.AlwaysRun,
			Disabled:        s.Disabled,
			Source:          s.Source,
			EffectiveInputs: g.EffectiveInputs(s),
		})
	}

	var groups []*graph.Group
	for _, grp := range g.Groups {
		if input.App == "" {
			groups = append(groups, grp.Clone())
			continue
		}
		if _, ok := usedGroups[grp.Key]; ok {
			groups = append(groups, grp.Clone())
		}
	}

	return nil, GraphOutput{
		Apps:           apps,
		OmittedApps:    slices.Clone(g.OmittedApps),
		GlobalInputs:   slices.Clone(g.GlobalInputs),
		GlobalExcludes: slices.Clone(g.GlobalExcludes),
		Groups:         groups,
		Steps:          steps,
	}, nil
}

func (h *handler) handlePlan(ctx context.Context, _ *sdkmcp.CallToolRequest, input PlanInput) (*sdkmcp.CallToolResult, *graph.Plan, error) {
	var mode gitdiff.Mode
	switch input.Mode {
	case "", string(gitdiff.ModeLocal):
		mode = gitdiff.ModeLocal
	case string(gitdiff.ModeCI):
		mode = gitdiff.ModeCI
	default:
		return nil, nil, fmt.Errorf("invalid mode %q (expected local or ci)", input.Mode)
	}

	g, err := h.loadGraph(ctx)
	if err != nil {
		return nil, nil, err
	}

	// Keep MCP strictly offline and read-only: never fetch remotes.
	diffRes := gitdiff.Detect(ctx, gitdiff.Options{
		Dir:       h.dir,
		Mode:      mode,
		BaseRef:   input.Base,
		FetchBase: false,
		All:       input.All,
		Logger:    h.logger,
	})

	plan, err := graph.Resolve(g, diffRes, graph.ResolveOptions{
		Only: input.Only,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("plan resolution failed: %w", err)
	}
	return nil, normalizePlanForJSON(plan), nil
}

func (h *handler) handleSimulate(ctx context.Context, _ *sdkmcp.CallToolRequest, input SimulateInput) (*sdkmcp.CallToolResult, *graph.Plan, error) {
	diffRes, err := gitdiff.Simulate(input.ChangedPaths)
	if err != nil {
		return nil, nil, err
	}

	g, err := h.loadGraph(ctx)
	if err != nil {
		return nil, nil, err
	}

	plan, err := graph.Resolve(g, diffRes, graph.ResolveOptions{
		Only: input.Only,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("plan resolution failed: %w", err)
	}
	return nil, normalizePlanForJSON(plan), nil
}

func (h *handler) handleValidate(ctx context.Context, _ *sdkmcp.CallToolRequest, input ValidateInput) (*sdkmcp.CallToolResult, *validate.Result, error) {
	res, err := validate.Check(ctx, validate.Options{
		Dir:    h.dir,
		Strict: input.Strict,
		Logger: h.logger,
	})
	if err != nil {
		return nil, nil, err
	}
	return nil, res, nil
}

func normalizePlanForJSON(p *graph.Plan) *graph.Plan {
	if p.Diff.ChangedPaths == nil {
		p.Diff.ChangedPaths = []string{}
	}
	if p.SelectedSteps == nil {
		p.SelectedSteps = []*graph.Step{}
	}
	if p.Decisions == nil {
		p.Decisions = []graph.Decision{}
	}
	return p
}
