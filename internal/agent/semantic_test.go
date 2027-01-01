package agent

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestTargetSignatureStable(t *testing.T) {
	a := TargetSignature("HTTPS://Example.COM/path/")
	b := TargetSignature("https://example.com/path")
	if a != b || len(a) != 64 {
		t.Fatalf("signature should be stable sha256: %s vs %s", a, b)
	}
	if TargetSignature("https://example.com/other") == a {
		t.Fatal("different targets must have different signatures")
	}
}

func TestSemanticUpsertAndIntentSearch(t *testing.T) {
	semanticTable = "short_link_semantic"
	defer func() { semanticTable = "aqicloud_link_0.short_link_semantic" }()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&ShortLinkSemantic{}); err != nil {
		t.Fatal(err)
	}
	if err := UpsertSemantic(db, 100, "ab1c2d0", "https://example.com/spring", SemanticInput{
		Title: "春季活动落地页", Tags: []string{"spring", "campaign"}, Campaign: "spring-sale", Audience: "new-users",
	}); err != nil {
		t.Fatal(err)
	}
	if err := UpsertSemantic(db, 100, "xy9z8a0", "https://example.com/docs", SemanticInput{
		Title: "开发者文档", Tags: []string{"docs"}, Campaign: "dev", Audience: "developers",
	}); err != nil {
		t.Fatal(err)
	}
	// Upsert must update rather than duplicate
	if err := UpsertSemantic(db, 100, "ab1c2d0", "https://example.com/spring", SemanticInput{
		Title: "春季大促落地页", Tags: []string{"spring"}, Campaign: "spring-sale", Audience: "vip",
	}); err != nil {
		t.Fatal(err)
	}

	matches, err := SearchSemantic(db, 100, SemanticQuery{Intent: "春季 大促", Limit: 10})
	if err != nil || len(matches) != 1 || matches[0].Code != "ab1c2d0" {
		t.Fatalf("intent search failed: %v %v", matches, err)
	}
	if matches[0].Campaign != "spring-sale" || matches[0].Audience != "vip" || matches[0].TargetSignature != TargetSignature("https://example.com/spring") {
		t.Fatalf("semantic metadata missing: %+v", matches[0])
	}
	byTag, err := SearchSemantic(db, 100, SemanticQuery{Tags: []string{"docs"}})
	if err != nil || len(byTag) != 1 || byTag[0].Code != "xy9z8a0" {
		t.Fatalf("tag search failed: %v %v", byTag, err)
	}
	// Strict account isolation
	other, err := SearchSemantic(db, 200, SemanticQuery{Intent: "春季"})
	if err != nil || len(other) != 0 {
		t.Fatalf("cross-account leak: %v %v", other, err)
	}
	if err := SetSemanticStatus(db, 100, "ab1c2d0", "INACTIVE"); err != nil {
		t.Fatal(err)
	}
	after, _ := SearchSemantic(db, 100, SemanticQuery{Campaign: "spring-sale"})
	if len(after) != 1 || after[0].Status != "INACTIVE" {
		t.Fatalf("status not updated: %v", after)
	}
}
