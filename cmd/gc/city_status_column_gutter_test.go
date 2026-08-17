package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/api"
)

// TestRenderCityStatusColumnNameGutter pins the fix for the gc status column
// collision reported in src-9g1: a name longer than the 24-character pad must
// still be separated from the token that follows it. Before the fix a 27-rune
// qualified name rendered as "src/core.control-dispatcherstopped" (no space),
// because "%-24s" emits an overrun name with zero trailing pad. The same class
// of bug affected the named-sessions, rigs, and conditional-writes blocks,
// which share the name column. padStatusName guarantees a >=2-space gutter.
func TestRenderCityStatusColumnNameGutter(t *testing.T) {
	// 27 runes: longer than statusNameColumnWidth (24), so the overrun branch
	// fires and emits exactly statusNameColumnGutter (2) trailing spaces.
	const longName = "src/core.control-dispatcher"

	snapshot := cityStatusSnapshot{
		CityName: "city",
		CityPath: "/home/user/city",
		Agents: []cityStatusAgentRow{{
			Agent: StatusAgentJSON{
				Name:          "core.control-dispatcher",
				QualifiedName: longName,
				Scope:         "rig",
			},
		}},
		NamedSessions: []cityStatusNamedSession{{
			Identity: longName,
			Status:   "materialized",
			Mode:     "on_demand",
		}},
		Rigs: []StatusRigJSON{{
			Name: longName,
			Path: "/tmp/dispatcher",
		}},
		// renderCityStatusText invokes renderConditionalWritesBlock itself, so
		// setting this exercises the capable/incapable rows in the same buffer.
		ConditionalWrites: &api.StatusConditionalWrites{
			Mode: "require", Origin: "config", Effective: "fail_closed",
			Stores: []api.StatusConditionalWriteStoreVerdict{
				{StoreID: longName, Kind: "bd", Probe: "capable", Latch: "unlatched", Capable: true},
				{StoreID: longName, Kind: "bd", Probe: "capable", Latch: "incapable", Capable: false, Reason: "rejected --if-revision"},
			},
		},
	}

	var stdout bytes.Buffer
	renderCityStatusText(snapshot, newFakeDrainOps(), &stdout)
	out := stdout.String()

	// Collisions the unfixed "%-24s" produced (an overrun name runs straight
	// into the next token). None may survive the gutter fix.
	for _, collision := range []string{
		"dispatcherstopped",      // agent row: name + "stopped"
		"dispatchermaterialized", // named session: name + status
		"dispatcherbd",           // conditional-writes: name + Kind column
	} {
		if strings.Contains(out, collision) {
			t.Errorf("output retains column collision %q:\n%s", collision, out)
		}
	}

	// Positive discriminators: the 2-space gutter must actually appear after
	// the overrun name. Without the fix these (with the doubled space) are
	// absent because "%-24s" emits an overrun name with no trailing pad.
	for _, want := range []string{
		longName + "  stopped",                  // agent row
		longName + "  materialized (on_demand)", // named session
		longName + "  /tmp/dispatcher",          // rig row (name gutter before path)
		longName + "  bd      capable",          // cw capable: name gutter + Kind col (bd padded to 8)
		longName + "  bd      INCAPABLE",        // cw incapable: name gutter + Kind col
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
