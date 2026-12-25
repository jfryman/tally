package server

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jfryman/tally/internal/digest"
	"github.com/jfryman/tally/internal/model"
	"github.com/jfryman/tally/internal/views"
)

// ItemOut is the compact item shape MCP tools return.
type ItemOut struct {
	Quiet     bool    `json:"quiet,omitempty"`
	Key       string  `json:"key"`
	Ref       string  `json:"ref"`
	Title     string  `json:"title"`
	URL       string  `json:"url"`
	Kind      string  `json:"kind"`
	State     string  `json:"state"`
	Score     float64 `json:"score"`
	Size      string  `json:"size,omitempty"`
	AgentOK   bool    `json:"agent_ok,omitempty"`
	BlockedOn string  `json:"blocked_on,omitempty"`
	Due       string  `json:"due,omitempty"`
}

// ListOut is a list result.
type ListOut struct {
	Count int       `json:"count"`
	Items []ItemOut `json:"items"`
}

func out(items []model.Item) ListOut {
	o := ListOut{Count: len(items), Items: make([]ItemOut, 0, len(items))}
	for _, it := range items {
		x := ItemOut{Quiet: it.Quiet, Key: it.Key, Ref: it.Ref, Title: it.Title, URL: it.URL, Kind: it.Kind, State: it.State, Score: it.Score, Size: it.Size, AgentOK: it.AgentOK, BlockedOn: it.BlockedOn}
		if it.Due != nil {
			x.Due = it.Due.Format("2006-01-02")
		}
		o.Items = append(o.Items, x)
	}
	return o
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// NextIn are tally_next's arguments.
type NextIn struct {
	N         int    `json:"n,omitempty" jsonschema:"how many items (default 10)"`
	AgentOnly bool   `json:"agent_only,omitempty" jsonschema:"only items an agent can finish unattended"`
	Source    string `json:"source,omitempty" jsonschema:"only this configured source"`
	Kind      string `json:"kind,omitempty" jsonschema:"only this kind: issue, mr, plan"`
}

// SearchIn are tally_search's arguments.
type SearchIn struct {
	Query string `json:"query" jsonschema:"words that must all appear in ref, title, project, labels or excerpt"`
	N     int    `json:"n,omitempty" jsonschema:"max results (default 20)"`
}

// ItemIn are tally_item's arguments.
type ItemIn struct {
	ID string `json:"id" jsonschema:"item key, short ref (group/repo#12) or URL"`
}

// WhoIn are tally_waiting_on's arguments.
type WhoIn struct {
	Who string `json:"who,omitempty" jsonschema:"person (tally name or username); default the configured owner"`
}

// StaleIn are tally_stale's arguments.
type StaleIn struct {
	N int `json:"n,omitempty" jsonschema:"max results (default 25)"`
}

// DigestIn are tally_digest's arguments.
type DigestIn struct {
	Who string `json:"who,omitempty" jsonschema:"person for the waiting section; default the configured owner"`
}

// ItemFull is tally_item's result.
type ItemFull struct {
	Item model.Item `json:"item"`
}

// MCP builds the MCP server. Every tool is read-only.
func (a *App) MCP() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "tally", Version: a.Version}, &mcp.ServerOptions{
		Instructions: "tally knows all open work across trackers and plan files, scored by impact × urgency ÷ effort + boosts. " +
			"Use tally_next for what to do next, tally_waiting_on for what waits on a person, tally_item for one item with its score explanation. " +
			"Every item has a url that links back to its source; tally never writes to sources.",
	})
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}

	mcp.AddTool(s, &mcp.Tool{Name: "tally_next", Description: "Top N unblocked, non-stale open items by score (bots and ideas left out).", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in NextIn) (*mcp.CallToolResult, ListOut, error) {
			items, err := a.View(ctx, "next", in.N, "", "", views.Filter{AgentOnly: in.AgentOnly, Source: in.Source, Kind: in.Kind})
			if err != nil {
				return nil, ListOut{}, err
			}
			return text(digest.List(items)), out(items), nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tally_search", Description: "Search open items by words.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in SearchIn) (*mcp.CallToolResult, ListOut, error) {
			if in.N <= 0 {
				in.N = 20
			}
			items, err := a.View(ctx, "search", in.N, "", in.Query, views.Filter{})
			if err != nil {
				return nil, ListOut{}, err
			}
			return text(digest.List(items)), out(items), nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tally_item", Description: "One item in full, with its score explanation.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in ItemIn) (*mcp.CallToolResult, ItemFull, error) {
			items, err := a.load(ctx)
			if err != nil {
				return nil, ItemFull{}, err
			}
			it, ok := views.Lookup(items, in.ID)
			if !ok {
				return nil, ItemFull{}, fmt.Errorf("no open item %q", in.ID)
			}
			return text(digest.Show(it)), ItemFull{Item: it}, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tally_waiting_on", Description: "Items waiting on a person: decisions, reviews of agent MRs, plans awaiting them.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in WhoIn) (*mcp.CallToolResult, ListOut, error) {
			items, err := a.View(ctx, "waiting", 0, in.Who, "", views.Filter{})
			if err != nil {
				return nil, ListOut{}, err
			}
			return text(digest.List(items)), out(items), nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tally_stale", Description: "Items with no human activity for the stale window, oldest first (housekeeping candidates).", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in StaleIn) (*mcp.CallToolResult, ListOut, error) {
			if in.N <= 0 {
				in.N = 25
			}
			items, err := a.View(ctx, "stale", in.N, "", "", views.Filter{})
			if err != nil {
				return nil, ListOut{}, err
			}
			return text(digest.List(items)), out(items), nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: "tally_digest", Description: "The daily digest as Markdown: top 10, waiting on the owner, stale count, bot noise, source status.", Annotations: ro},
		func(ctx context.Context, _ *mcp.CallToolRequest, in DigestIn) (*mcp.CallToolResult, any, error) {
			md, err := a.Digest(ctx, in.Who)
			if err != nil {
				return nil, nil, err
			}
			return text(md), nil, nil
		})
	return s
}
