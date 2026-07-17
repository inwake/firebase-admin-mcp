package main

import "testing"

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
