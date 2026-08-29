package main

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/firestore"
	"cloud.google.com/go/firestore/apiv1/firestorepb"
)

func TestParseStartupConfigUsesCommandLineFlags(t *testing.T) {
	environment := map[string]string{
		"SERVICE_ACCOUNT_KEY_PATH":       "env-credentials.json",
		"FIREBASE_PROJECT_ID":            "env-project",
		"FIREBASE_STORAGE_BUCKET":        "env-bucket",
		"FIREBASE_MCP_ALLOW_WRITES":      "0",
		"GOOGLE_APPLICATION_CREDENTIALS": "adc-credentials.json",
	}

	config, err := parseStartupConfig([]string{
		"--credentials", "flag-credentials.json",
		"--project", "flag-project",
		"--bucket", "flag-bucket",
		"--allow-writes",
	}, func(key string) string {
		return environment[key]
	})
	if err != nil {
		t.Fatalf("parse startup config: %v", err)
	}

	if config.credentialsPath != "flag-credentials.json" {
		t.Fatalf("credentials path = %q, want flag-credentials.json", config.credentialsPath)
	}
	if config.projectID != "flag-project" {
		t.Fatalf("project ID = %q, want flag-project", config.projectID)
	}
	if config.storageBucket != "flag-bucket" {
		t.Fatalf("storage bucket = %q, want flag-bucket", config.storageBucket)
	}
	if !config.allowWrites {
		t.Fatal("allow writes = false, want true")
	}
}

func TestParseStartupConfigAcceptsBooleanWriteEnvironmentValue(t *testing.T) {
	config, err := parseStartupConfig(nil, func(key string) string {
		if key == "FIREBASE_MCP_ALLOW_WRITES" {
			return "true"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("parse startup config: %v", err)
	}
	if !config.allowWrites {
		t.Fatal("allow writes = false, want true")
	}
}

func TestParseStartupConfigUsesGoogleCloudProjectFallback(t *testing.T) {
	config, err := parseStartupConfig(nil, func(key string) string {
		if key == "GOOGLE_CLOUD_PROJECT" {
			return "adc-project"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("parse startup config: %v", err)
	}
	if config.projectID != "adc-project" {
		t.Fatalf("project ID = %q, want adc-project", config.projectID)
	}
}

func TestParseStartupConfigRejectsUnexpectedArguments(t *testing.T) {
	_, err := parseStartupConfig([]string{"credentials.json"}, func(string) string { return "" })
	if err == nil {
		t.Fatal("parse startup config succeeded, want an error")
	}
}

func TestParseStartupConfigEnablesLocalFileWritesExplicitly(t *testing.T) {
	config, err := parseStartupConfig([]string{"--allow-local-writes"}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("parse startup config: %v", err)
	}
	if !config.allowLocalWrites {
		t.Fatal("allow local writes = false, want true")
	}
}

func TestToolPermissionErrorEnforcesIndependentWritePolicies(t *testing.T) {
	tests := []struct {
		name             string
		tool             string
		allowWrites      bool
		allowLocalWrites bool
		wantError        bool
	}{
		{name: "read tool", tool: "firestore_get_document", wantError: false},
		{name: "Firebase mutation blocked", tool: "firestore_set_document", wantError: true},
		{name: "Firebase mutation enabled", tool: "firestore_set_document", allowWrites: true, wantError: false},
		{name: "local download blocked", tool: "storage_download_object", wantError: true},
		{name: "local download enabled", tool: "storage_download_object", allowLocalWrites: true, wantError: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := toolPermissionError(test.tool, test.allowWrites, test.allowLocalWrites)
			if (err != nil) != test.wantError {
				t.Fatalf("permission error = %v, want error %v", err, test.wantError)
			}
		})
	}
}

func TestToolsIncludesCollectionGroupQuery(t *testing.T) {
	for _, candidate := range tools() {
		if candidate["name"] == "firestore_query_collection_group" {
			return
		}
	}
	t.Fatal("firestore_query_collection_group was not registered")
}

func TestCollectionGroupQuerySchemaRequiresCollectionID(t *testing.T) {
	var candidate map[string]any
	for _, tool := range tools() {
		if tool["name"] == "firestore_query_collection_group" {
			candidate = tool
			break
		}
	}
	if candidate == nil {
		t.Fatal("firestore_query_collection_group was not registered")
	}
	schema := candidate["inputSchema"].(map[string]any)
	required := schema["required"].([]string)
	if len(required) != 1 || required[0] != "collectionId" {
		t.Fatalf("required = %v, want [collectionId]", required)
	}
}

func TestQueryCollectionGroupRejectsCollectionPath(t *testing.T) {
	db := &firestore.Client{}
	_, err := queryCollectionGroup(context.Background(), db, queryCollectionGroupArgs{CollectionID: "users/id/minutes"})
	if err == nil || !strings.Contains(err.Error(), "not a path") {
		t.Fatalf("error = %v, want collection path validation error", err)
	}
}

func TestQueryCollectionGroupRejectsDocumentOptionsInCountMode(t *testing.T) {
	db := &firestore.Client{}
	_, err := queryCollectionGroup(context.Background(), db, queryCollectionGroupArgs{
		CollectionID: "minutes",
		ResultMode:   "count",
		Limit:        20,
	})
	if err == nil || !strings.Contains(err.Error(), "apply only") {
		t.Fatalf("error = %v, want count mode option validation error", err)
	}
}

func TestCountFromAggregationResult(t *testing.T) {
	result := firestore.AggregationResult{
		"count": &firestorepb.Value{ValueType: &firestorepb.Value_IntegerValue{IntegerValue: 42}},
	}
	count, err := countFromAggregationResult(result, "count")
	if err != nil {
		t.Fatal(err)
	}
	if count != 42 {
		t.Fatalf("count = %d, want 42", count)
	}
}

func TestCountFromAggregationResultRejectsMissingCount(t *testing.T) {
	_, err := countFromAggregationResult(firestore.AggregationResult{}, "count")
	if err == nil {
		t.Fatal("expected missing count error")
	}
}
