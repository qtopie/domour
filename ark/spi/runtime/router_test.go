package runtime_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/qtopie/domour/ark/spi/runtime"
)

func TestDefaultDualPathwayRouter_Routing(t *testing.T) {
	r := runtime.NewDefaultDualPathwayRouter()
	ctx := context.Background()

	// 1. Test Low Road (Fast Path -> Secondary Core)
	fastQueries := []string{"hello", "你好", "ping", "calc 2+2"}
	for _, q := range fastQueries {
		dec, err := r.Route(ctx, "s1", q, nil)
		if err != nil {
			t.Fatalf("unexpected error for %q: %v", q, err)
		}
		if dec.TargetCore != runtime.CoreSecondary {
			t.Errorf("expected CoreSecondary for query %q, got %s", q, dec.TargetCore)
		}
		if !dec.FastPath {
			t.Errorf("expected FastPath=true for query %q", q)
		}
	}

	// 2. Test High Road (Deep Path -> Primary Core)
	deepQueries := []string{"请帮我深度思考并设计插件化架构", "refactor the storage layer and analyze dependencies"}
	for _, q := range deepQueries {
		dec, err := r.Route(ctx, "s2", q, nil)
		if err != nil {
			t.Fatalf("unexpected error for %q: %v", q, err)
		}
		if dec.TargetCore != runtime.CorePrimary {
			t.Errorf("expected CorePrimary for query %q, got %s", q, dec.TargetCore)
		}
		if dec.FastPath {
			t.Errorf("expected FastPath=false for query %q", q)
		}
	}

	// 3. Test Meta override
	metaOverride := map[string]string{"target_core": "secondary"}
	dec, err := r.Route(ctx, "s3", "very complex task but forced override", metaOverride)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dec.TargetCore != runtime.CoreSecondary || !dec.FastPath {
		t.Errorf("meta override failed, got %+v", dec)
	}
}

// [SPEC-SPI-008] Role hints emit capability tags without bypassing ModeMappings / ModelRegistry.
func TestDefaultDualPathwayRouter_RoleTagHints(t *testing.T) {
	r := runtime.NewDefaultDualPathwayRouter()
	ctx := context.Background()

	cases := []struct {
		role       string
		wantCore   runtime.CoreTarget
		wantFast   bool
		wantMode   string
		wantReq    []string
		wantPrefer []string
	}{
		{
			role:       "planner",
			wantCore:   runtime.CorePrimary,
			wantFast:   false,
			wantMode:   "planner",
			wantReq:    []string{"reasoning"},
			wantPrefer: []string{"deep", "pro"},
		},
		{
			role:       "reviewer",
			wantCore:   runtime.CorePrimary,
			wantFast:   false,
			wantMode:   "react",
			wantReq:    []string{"reasoning"},
			wantPrefer: []string{"deep", "pro"},
		},
		{
			role:       "executor",
			wantCore:   runtime.CoreSecondary,
			wantFast:   false,
			wantMode:   "react",
			wantReq:    nil,
			wantPrefer: []string{"flash", "fast"},
		},
	}

	for _, tc := range cases {
		dec, err := r.Route(ctx, "s-role", "process task", map[string]string{"role": tc.role})
		if err != nil {
			t.Fatalf("role %q returned error: %v", tc.role, err)
		}
		if dec.TargetCore != tc.wantCore || dec.FastPath != tc.wantFast || dec.Mode != tc.wantMode {
			t.Errorf("role %q got (%s, fast=%v, mode=%s), want (%s, fast=%v, mode=%s)",
				tc.role, dec.TargetCore, dec.FastPath, dec.Mode, tc.wantCore, tc.wantFast, tc.wantMode)
		}
		if !reflect.DeepEqual(dec.RequiredTags, tc.wantReq) {
			t.Errorf("role %q RequiredTags = %v, want %v", tc.role, dec.RequiredTags, tc.wantReq)
		}
		if !reflect.DeepEqual(dec.PreferTags, tc.wantPrefer) {
			t.Errorf("role %q PreferTags = %v, want %v", tc.role, dec.PreferTags, tc.wantPrefer)
		}
	}
}
