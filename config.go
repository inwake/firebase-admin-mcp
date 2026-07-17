package main

import (
	"flag"
	"fmt"
	"io"
	"strconv"
)

type startupConfig struct {
	credentialsPath  string
	projectID        string
	storageBucket    string
	allowWrites      bool
	allowLocalWrites bool
}

func parseStartupConfig(args []string, getenv func(string) string) (startupConfig, error) {
	allowWrites, err := parseOptionalBool(getenv("FIREBASE_MCP_ALLOW_WRITES"))
	if err != nil {
		return startupConfig{}, fmt.Errorf("FIREBASE_MCP_ALLOW_WRITES: %w", err)
	}
	allowLocalWrites, err := parseOptionalBool(getenv("FIREBASE_MCP_ALLOW_LOCAL_WRITES"))
	if err != nil {
		return startupConfig{}, fmt.Errorf("FIREBASE_MCP_ALLOW_LOCAL_WRITES: %w", err)
	}
	config := startupConfig{
		credentialsPath:  getenv("SERVICE_ACCOUNT_KEY_PATH"),
		projectID:        firstNonEmpty(getenv("FIREBASE_PROJECT_ID"), getenv("GOOGLE_CLOUD_PROJECT"), getenv("GCLOUD_PROJECT")),
		storageBucket:    firstNonEmpty(getenv("FIREBASE_STORAGE_BUCKET"), getenv("GOOGLE_CLOUD_STORAGE_BUCKET"), getenv("GCS_BUCKET")),
		allowWrites:      allowWrites,
		allowLocalWrites: allowLocalWrites,
	}

	flags := flag.NewFlagSet(serverName, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&config.credentialsPath, "credentials", config.credentialsPath, "path to a service-account JSON file")
	flags.StringVar(&config.projectID, "project", config.projectID, "Firebase/Google Cloud project ID")
	flags.StringVar(&config.storageBucket, "bucket", config.storageBucket, "default Cloud Storage bucket")
	flags.BoolVar(&config.allowWrites, "allow-writes", config.allowWrites, "enable Firestore and Storage mutations")
	flags.BoolVar(&config.allowLocalWrites, "allow-local-writes", config.allowLocalWrites, "allow tools to create or replace local files")
	if err := flags.Parse(args); err != nil {
		return startupConfig{}, err
	}
	if flags.NArg() != 0 {
		return startupConfig{}, fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	return config, nil
}

func parseOptionalBool(value string) (bool, error) {
	if value == "" {
		return false, nil
	}
	return strconv.ParseBool(value)
}

func printStartupUsage(output io.Writer) {
	fmt.Fprintf(output, `Usage: %s [options]

Options:
  --credentials PATH  Service-account JSON file. Omit to use Application Default Credentials.
  --project ID        Firebase/Google Cloud project. Usually detected automatically.
  --bucket NAME       Default Cloud Storage bucket. Usually detected automatically.
  --allow-writes      Enable Firestore and Storage mutations. Off by default.
  --allow-local-writes
                      Allow tools to create or replace local files. Off by default.
  --help              Show this help.

Legacy FIREBASE_* environment variables remain supported as fallbacks.
`, serverName)
}
