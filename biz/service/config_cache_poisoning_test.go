package service

import (
	"context"
	"testing"

	"github.com/yi-nology/rainbow_bridge/biz/dal/model"
	"github.com/yi-nology/rainbow_bridge/pkg/database"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestListConfigsAsMapFiltersIsPermWithoutSharedCachePoisoning(t *testing.T) {
	db, err := gorm.Open(database.OpenSQLiteDialector(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.Environment{}, &model.Pipeline{}, &model.Config{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	active := model.ActiveSlotActive
	env := model.Environment{EnvironmentID: "env-1", ActiveSlot: &active, EnvironmentKey: "prod", EnvironmentName: "Prod"}
	if err := db.Create(&env).Error; err != nil {
		t.Fatalf("create env: %v", err)
	}
	pipe := model.Pipeline{ScopeID: "scope-1", EnvironmentID: env.EnvironmentID, EnvironmentKey: "prod", PipelineKey: "web", ActiveSlot: &active, PipelineName: "Web"}
	if err := db.Create(&pipe).Error; err != nil {
		t.Fatalf("create pipeline: %v", err)
	}
	pub := model.Config{ScopeID: pipe.ScopeID, EnvironmentKey: "prod", PipelineKey: "web", ResourceKey: "r-pub", Alias: "app.title", Name: "Title", Content: "Rainbow", Type: "text", IsPerm: false}
	priv := model.Config{ScopeID: pipe.ScopeID, EnvironmentKey: "prod", PipelineKey: "web", ResourceKey: "r-priv", Alias: "app.secret_flag", Name: "Secret", Content: "enabled", Type: "text", IsPerm: true}
	if err := db.Create(&pub).Error; err != nil {
		t.Fatalf("create pub: %v", err)
	}
	if err := db.Create(&priv).Error; err != nil {
		t.Fatalf("create priv: %v", err)
	}

	logic := NewLogic(db, nil)

	// Authenticated admin sees both public and is_perm=true keys
	adminCtx := WithAdminIdentity(context.Background(), AdminIdentity{UserID: 1, Username: "admin", Role: "admin"})
	adminMap, err := logic.ListConfigsAsMap(adminCtx, "prod", "web")
	if err != nil {
		t.Fatalf("admin ListConfigsAsMap: %v", err)
	}
	if adminMap["app.title"] != "Rainbow" || adminMap["app.secret_flag"] != "enabled" {
		t.Fatalf("admin map mismatch: %+v", adminMap)
	}

	// Unauthenticated caller MUST NOT see is_perm=true entries
	anonMap, err := logic.ListConfigsAsMap(context.Background(), "prod", "web")
	if err != nil {
		t.Fatalf("anon ListConfigsAsMap: %v", err)
	}
	if anonMap["app.title"] != "Rainbow" {
		t.Fatalf("anon map missing public key: %+v", anonMap)
	}
	if _, leaked := anonMap["app.secret_flag"]; leaked {
		t.Fatalf("is_perm=true entry leaked to unauthenticated caller: %+v", anonMap)
	}
}
