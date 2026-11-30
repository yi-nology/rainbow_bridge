package service

import (
	"encoding/json"
	"errors"
	"testing"

	envpb "github.com/yi-nology/rainbow_bridge/biz/model/environment"
	plpb "github.com/yi-nology/rainbow_bridge/biz/model/pipeline"
)

// TestGetRuntimeOverviewExposesSortOrder 校验公开 overview 链路带出管理端配置的 sort_order,
// 且返回顺序与 sort_order 升序一致(消费端没有管理员凭据时也能还原展示顺序)。
func TestGetRuntimeOverviewExposesSortOrder(t *testing.T) {
	svc := newFreezeService(t)
	ctx := adminTestContext()

	// 故意先建排序靠后的环境再建靠前的:返回顺序必须由 sort_order 决定,而不是创建顺序。
	for _, env := range []struct {
		key   string
		name  string
		order int32
	}{
		{"qa_late", "Late", 30},
		{"qa_early", "Early", 10},
	} {
		if err := svc.AddEnvironment(ctx, &envpb.Environment{
			EnvironmentKey:  env.key,
			EnvironmentName: env.name,
			SortOrder:       env.order,
			IsActive:        true,
		}); err != nil && !errors.Is(err, ErrEnvironmentKeyExists) {
			t.Fatalf("add environment %s: %v", env.key, err)
		}
	}
	// 每个环境都会带一个 sort_order=0 的默认渠道。
	for _, pl := range []struct {
		env   string
		key   string
		order int32
	}{
		{"qa_late", "team_c", 50},
		{"qa_late", "team_a", 10},
		{"qa_late", "team_b", 30},
		{"qa_early", "team_x", 5},
	} {
		if err := svc.AddPipeline(ctx, pl.env, &plpb.Pipeline{
			PipelineKey:  pl.key,
			PipelineName: pl.key,
			SortOrder:    pl.order,
			IsActive:     true,
		}); err != nil && !errors.Is(err, ErrPipelineKeyExists) {
			t.Fatalf("add pipeline %s/%s: %v", pl.env, pl.key, err)
		}
	}

	resp, err := svc.GetRuntimeOverview(ctx)
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	if resp.GetCode() != 200 || resp.GetData() == nil {
		t.Fatalf("unexpected envelope: %+v", resp)
	}
	list := resp.GetData().GetList()
	if len(list) != 2 {
		t.Fatalf("expected 2 environments, got %d: %+v", len(list), list)
	}

	// 环境按 sort_order 升序:qa_early(10) 在 qa_late(30) 之前。
	if list[0].GetEnvironmentKey() != "qa_early" || list[0].GetSortOrder() != 10 {
		t.Fatalf("first environment: %+v", list[0])
	}
	if list[1].GetEnvironmentKey() != "qa_late" || list[1].GetSortOrder() != 30 {
		t.Fatalf("second environment: %+v", list[1])
	}

	// 渠道按 sort_order 升序:默认渠道(0) 在前,随后 team_a(10)、team_b(30)、team_c(50)。
	wantKeys := []string{"default", "team_a", "team_b", "team_c"}
	wantOrders := []int32{0, 10, 30, 50}
	pipelines := list[1].GetPipelines()
	if len(pipelines) != len(wantKeys) {
		t.Fatalf("expected %d pipelines, got %d: %+v", len(wantKeys), len(pipelines), pipelines)
	}
	for i, pl := range pipelines {
		if pl.GetPipelineKey() != wantKeys[i] || pl.GetSortOrder() != wantOrders[i] {
			t.Fatalf("pipeline %d: key=%s sort_order=%d", i, pl.GetPipelineKey(), pl.GetSortOrder())
		}
	}

	// 老字段保持不变:新增字段是纯增量,原有消费方读取的字段一个都不能少。
	for _, env := range list {
		if env.GetEnvironmentKey() == "" || env.GetEnvironmentName() == "" || env.GetEnvironmentId() == "" {
			t.Fatalf("legacy environment fields missing: %+v", env)
		}
		for _, pl := range env.GetPipelines() {
			if pl.GetPipelineKey() == "" || pl.GetPipelineName() == "" ||
				pl.GetScopeId() == "" || pl.GetEnvironmentId() == "" {
				t.Fatalf("legacy pipeline fields missing: %+v", pl)
			}
		}
	}
}

// TestRuntimeOverviewJSONCarriesSortOrder 校验 JSON 响应体带出 sort_order,
// 老消费方即使不认这个新字段也能照常解析。
func TestRuntimeOverviewJSONCarriesSortOrder(t *testing.T) {
	svc := newFreezeService(t)
	ctx := adminTestContext()

	if err := svc.AddEnvironment(ctx, &envpb.Environment{
		EnvironmentKey:  "qa_json",
		EnvironmentName: "JSON",
		SortOrder:       7,
		IsActive:        true,
	}); err != nil && !errors.Is(err, ErrEnvironmentKeyExists) {
		t.Fatalf("add environment: %v", err)
	}
	if err := svc.AddPipeline(ctx, "qa_json", &plpb.Pipeline{
		PipelineKey:  "team_a",
		PipelineName: "team_a",
		SortOrder:    11,
		IsActive:     true,
	}); err != nil && !errors.Is(err, ErrPipelineKeyExists) {
		t.Fatalf("add pipeline: %v", err)
	}

	resp, err := svc.GetRuntimeOverview(ctx)
	if err != nil {
		t.Fatalf("overview: %v", err)
	}
	body, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal overview: %v", err)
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
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode overview: %v (%s)", err, body)
	}
	if payload.Code != 200 || payload.Msg != "OK" || payload.Data.Total != 1 {
		t.Fatalf("unexpected envelope: %+v", payload)
	}
	env := payload.Data.List[0]
	if env.EnvironmentKey != "qa_json" || env.SortOrder != 7 {
		t.Fatalf("environment payload: %+v", env)
	}
	if len(env.Pipelines) != 2 {
		t.Fatalf("pipelines payload: %+v", env.Pipelines)
	}
	if env.Pipelines[1].PipelineKey != "team_a" || env.Pipelines[1].SortOrder != 11 {
		t.Fatalf("pipeline payload: %+v", env.Pipelines)
	}
}
