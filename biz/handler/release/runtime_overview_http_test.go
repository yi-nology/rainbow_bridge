package release

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	runtimehandler "github.com/yi-nology/rainbow_bridge/biz/handler/runtime"
	envpb "github.com/yi-nology/rainbow_bridge/biz/model/environment"
	plpb "github.com/yi-nology/rainbow_bridge/biz/model/pipeline"
	runtimerouter "github.com/yi-nology/rainbow_bridge/biz/router/runtime"
	"github.com/yi-nology/rainbow_bridge/biz/service"
)

// TestRuntimeOverviewHTTPExposesSortOrder 校验公开的 GET /api/v1/runtime/overview
// 在响应体里带出 sort_order,消费端没有管理员凭据时也能还原管理端配置的顺序。
func TestRuntimeOverviewHTTPExposesSortOrder(t *testing.T) {
	f := newHandlerFixture(t)
	runtimehandler.SetService(f.svc)
	t.Cleanup(func() { runtimehandler.SetService(nil) })
	runtimerouter.Register(f.engine)

	ctx := service.WithAdminIdentity(context.Background(), service.AdminIdentity{UserID: 1, Username: "admin", Role: "admin"})
	if err := f.svc.AddEnvironment(ctx, &envpb.Environment{
		EnvironmentKey:  "qa_sorted",
		EnvironmentName: "Sorted",
		SortOrder:       30,
		IsActive:        true,
	}); err != nil {
		t.Fatalf("add environment: %v", err)
	}
	for _, pl := range []struct {
		key   string
		order int32
	}{
		{"team_c", 50},
		{"team_a", 10},
	} {
		if err := f.svc.AddPipeline(ctx, "qa_sorted", &plpb.Pipeline{
			PipelineKey:  pl.key,
			PipelineName: pl.key,
			SortOrder:    pl.order,
			IsActive:     true,
		}); err != nil {
			t.Fatalf("add pipeline %s: %v", pl.key, err)
		}
	}

	r := ut.PerformRequest(f.engine.Engine, "GET", "/api/v1/runtime/overview", nil)
	if r.Code != 200 {
		t.Fatalf("overview: %d %s", r.Code, r.Body.String())
	}
	raw := r.Body.String()
	if !strings.Contains(raw, `"sort_order":10`) || !strings.Contains(raw, `"sort_order":50`) {
		t.Fatalf("overview body misses sort_order: %s", raw)
	}

	var payload struct {
		Code int32  `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Total int `json:"total"`
			List  []struct {
				EnvironmentKey string `json:"environment_key"`
				SortOrder      int32  `json:"sort_order"`
				Pipelines      []struct {
					PipelineKey string `json:"pipeline_key"`
					SortOrder   int32  `json:"sort_order"`
				} `json:"pipelines"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode overview: %v (%s)", err, raw)
	}
	if payload.Code != 200 || payload.Msg != "OK" {
		t.Fatalf("unexpected envelope: %+v", payload)
	}

	var found bool
	for _, env := range payload.Data.List {
		if env.EnvironmentKey != "qa_sorted" {
			continue
		}
		found = true
		if env.SortOrder != 30 {
			t.Fatalf("environment sort_order: %+v", env)
		}
		wantKeys := []string{"default", "team_a", "team_c"}
		wantOrders := []int32{0, 10, 50}
		if len(env.Pipelines) != len(wantKeys) {
			t.Fatalf("pipelines: %+v", env.Pipelines)
		}
		for i, pl := range env.Pipelines {
			if pl.PipelineKey != wantKeys[i] || pl.SortOrder != wantOrders[i] {
				t.Fatalf("pipeline %d: %+v", i, pl)
			}
		}
	}
	if !found {
		t.Fatalf("environment qa_sorted missing: %s", raw)
	}
}
