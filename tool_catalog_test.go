package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestToolSearchReturnsSummariesAndPagesResults(t *testing.T) {
	manager := newMCPManager()
	manager.addTool("home", nil, &mcp.Tool{
		Name:        "weather_current",
		Description: "Read the current weather for a location.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
	})
	manager.addTool("home", nil, &mcp.Tool{
		Name:        "weather_forecast",
		Description: "Read the weather forecast.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	})
	manager.addTool("home", nil, &mcp.Tool{
		Name:        "light_switch",
		Description: "Control a light.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	})

	page, selected, err := manager.searchTools("weather", 0, 1)
	if err != nil || len(page.Results) != 1 || len(selected) != 1 || !page.HasMore || page.NextOffset != 1 {
		t.Fatalf("first page = %+v, selected=%d, error=%v", page, len(selected), err)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "inputSchema") || strings.Contains(string(raw), "outputSchema") {
		t.Fatalf("search result leaked schema: %s", raw)
	}
	next, _, err := manager.searchTools("weather", page.NextOffset, 1)
	if err != nil || len(next.Results) != 1 || next.Results[0].Name == page.Results[0].Name || next.HasMore {
		t.Fatalf("second page = %+v, error=%v", next, err)
	}
}

func TestDiscoveryOffsetSupportsCatalogsLargerThanOneServerLimit(t *testing.T) {
	want := maxMCPTools + 1
	got, err := discoveryOffset(map[string]any{"offset": float64(want)})
	if err != nil || got != want {
		t.Fatalf("offset = %d, error = %v, want %d", got, err, want)
	}
}

func TestToolDiscoveryRequiresSearchBeforeInspectAndExposesOneSchema(t *testing.T) {
	manager := newMCPManager()
	manager.addTool("home", nil, &mcp.Tool{
		Name:         "weather_current",
		Description:  "Read the current weather.",
		InputSchema:  map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
		OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"temperature": map[string]any{"type": "number"}}},
	})
	manager.addTool("home", nil, &mcp.Tool{
		Name:        "light_switch",
		Description: "Control a light.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	})
	discovery := newToolDiscovery()

	if _, _, err := discovery.call(manager, inspectToolName, map[string]any{"name": "home__weather_current"}, 12); err == nil {
		t.Fatal("inspection was accepted before catalog search")
	}
	if _, handled, err := discovery.call(manager, searchToolsName, map[string]any{"query": "weather"}, 12); !handled || err != nil {
		t.Fatalf("search handled=%v, error=%v", handled, err)
	}
	inspection, handled, err := discovery.call(manager, inspectToolName, map[string]any{"name": "home__weather_current"}, 12)
	if !handled || err != nil || !strings.Contains(inspection, "inputSchema") ||
		!strings.Contains(inspection, "outputSchema") || !strings.Contains(inspection, "Read the current weather") {
		t.Fatalf("inspection handled=%v, result=%s, error=%v", handled, inspection, err)
	}
	visible := discovery.tools()
	if len(visible) != 3 || visible[2].Name != "home__weather_current" {
		t.Fatalf("visible tools = %+v, want only meta tools plus inspected tool", visible)
	}
}
