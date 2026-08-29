package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/firestore"
	"cloud.google.com/go/firestore/apiv1/firestorepb"
	gcs "cloud.google.com/go/storage"
	firebase "firebase.google.com/go/v4"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

const serverName = "firebase-admin-mcp"
const serverVersion = "0.4.0"
const protocolVersion = "2024-11-05"
const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

const maxReadBytes = 5 * 1024 * 1024
const defaultReadBytes = 256 * 1024

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id,omitempty"`
	Result  any       `json:"result,omitempty"`
	Error   *rpcError `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type toolCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type contentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolResult struct {
	Content []contentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type serviceAccountInfo struct {
	ProjectID    string `json:"project_id"`
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
}

type appState struct {
	db               *firestore.Client
	storage          *gcs.Client
	projectID        string
	keyPath          string
	credentialMode   string
	serviceAccount   serviceAccountInfo
	allowWrites      bool
	allowLocalWrites bool
	storageBucket    string

	defaultBucketOnce sync.Once
	defaultBucket     string
	defaultBucketErr  error
}

var (
	stateOnce sync.Once
	state     *appState
	stateErr  error
	startup   startupConfig
)

func main() {
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	config, err := parseStartupConfig(os.Args[1:], os.Getenv)
	if errors.Is(err, flag.ErrHelp) {
		printStartupUsage(os.Stderr)
		return
	}
	if err != nil {
		log.Fatalf("invalid startup configuration: %v", err)
	}
	startup = config

	scanner := bufio.NewScanner(os.Stdin)
	buffer := make([]byte, 0, 1024*1024)
	scanner.Buffer(buffer, 32*1024*1024)

	encoder := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			log.Printf("invalid JSON-RPC message: %v", err)
			continue
		}

		res, shouldReply := handle(context.Background(), req)
		if shouldReply {
			if err := encoder.Encode(res); err != nil {
				log.Printf("failed writing response: %v", err)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		log.Printf("stdin scanner error: %v", err)
	}
}

func handle(ctx context.Context, req rpcRequest) (rpcResponse, bool) {
	if req.ID == nil {
		return rpcResponse{}, false
	}

	ok := func(result any) (rpcResponse, bool) {
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}, true
	}
	fail := func(code int, message string) (rpcResponse, bool) {
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{Code: code, Message: message}}, true
	}

	switch req.Method {
	case "initialize":
		return ok(map[string]any{
			"protocolVersion": protocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": serverName, "version": serverVersion},
		})
	case "ping":
		return ok(map[string]any{})
	case "tools/list":
		return ok(map[string]any{"tools": tools()})
	case "tools/call":
		var params toolCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return fail(-32602, "invalid tools/call params: "+err.Error())
		}
		result, err := callTool(ctx, params.Name, params.Arguments)
		if err != nil {
			return ok(toolResult{IsError: true, Content: []contentItem{{Type: "text", Text: err.Error()}}})
		}
		return ok(toolResult{Content: []contentItem{{Type: "text", Text: result}}})
	case "resources/list", "prompts/list":
		return ok(map[string]any{})
	default:
		return fail(-32601, "method not found: "+req.Method)
	}
}

func getState(ctx context.Context) (*appState, error) {
	stateOnce.Do(func() { state, stateErr = initFirebase(ctx, startup) })
	return state, stateErr
}

func initFirebase(ctx context.Context, config startupConfig) (*appState, error) {
	projectID := config.projectID
	serviceAccount := serviceAccountInfo{}
	credentialMode := "application_default"
	clientOptions := []option.ClientOption{}

	if config.credentialsPath != "" {
		var err error
		serviceAccount, err = readServiceAccount(config.credentialsPath)
		if err != nil {
			return nil, err
		}
		projectID = firstNonEmpty(projectID, serviceAccount.ProjectID)
		credentialMode = "service_account_file"
		clientOptions = append(clientOptions, option.WithCredentialsFile(config.credentialsPath))
	} else {
		credentials, err := google.FindDefaultCredentials(ctx, cloudPlatformScope)
		if err != nil {
			return nil, fmt.Errorf("find Application Default Credentials: %w; run 'gcloud auth application-default login' or pass --credentials PATH", err)
		}
		projectID = firstNonEmpty(projectID, credentials.ProjectID)
		clientOptions = append(clientOptions, option.WithCredentials(credentials))
		if len(credentials.JSON) != 0 {
			_ = json.Unmarshal(credentials.JSON, &serviceAccount)
		}
	}

	if projectID == "" {
		return nil, errors.New("Firebase project could not be detected; pass --project ID or set FIREBASE_PROJECT_ID")
	}

	conf := &firebase.Config{ProjectID: projectID}
	app, err := firebase.NewApp(ctx, conf, clientOptions...)
	if err != nil {
		return nil, fmt.Errorf("initialize Firebase Admin app: %w", err)
	}

	db, err := app.Firestore(ctx)
	if err != nil {
		return nil, fmt.Errorf("initialize Firestore client: %w", err)
	}

	storageClient, err := gcs.NewClient(ctx, clientOptions...)
	if err != nil {
		return nil, fmt.Errorf("initialize Cloud Storage client: %w", err)
	}

	log.Printf("initialized Firebase Admin MCP project=%s credentials=%s allowWrites=%v allowLocalWrites=%v", projectID, credentialMode, config.allowWrites, config.allowLocalWrites)
	return &appState{
		db:               db,
		storage:          storageClient,
		projectID:        projectID,
		keyPath:          config.credentialsPath,
		credentialMode:   credentialMode,
		serviceAccount:   serviceAccount,
		allowWrites:      config.allowWrites,
		allowLocalWrites: config.allowLocalWrites,
		storageBucket:    config.storageBucket,
	}, nil
}

func readServiceAccount(path string) (serviceAccountInfo, error) {
	bytes, err := os.ReadFile(path)
	if err != nil {
		return serviceAccountInfo{}, fmt.Errorf("read service account key %s: %w", path, err)
	}
	var payload serviceAccountInfo
	if err := json.Unmarshal(bytes, &payload); err != nil {
		return serviceAccountInfo{}, fmt.Errorf("parse service account key %s: %w", path, err)
	}
	if payload.ProjectID == "" || payload.ClientEmail == "" {
		return serviceAccountInfo{}, fmt.Errorf("service account key %s is missing project_id or client_email", path)
	}
	return payload, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func tools() []map[string]any {
	return []map[string]any{
		tool("firebase_get_status", "Show Firebase Admin MCP project, credential mode, write policy, and default Storage bucket status.", objectSchema(map[string]any{}, nil)),
		tool("firestore_get_document", "Read one Firestore document by document path.", objectSchema(map[string]any{
			"path": stringProp("Document path, e.g. users/userId or users/userId/recordings/recordingId."),
		}, []string{"path"})),
		tool("firestore_list_collection", "List documents in a Firestore collection.", objectSchema(map[string]any{
			"path":      stringProp("Collection path, e.g. users or users/userId/recordings."),
			"limit":     numberProp("Maximum documents to return. Defaults to 20, max 200."),
			"orderBy":   stringProp("Optional field name to order by."),
			"direction": enumProp("asc or desc. Defaults to asc.", []string{"asc", "desc"}),
		}, []string{"path"})),
		tool("firestore_query_collection", "Query a collection with simple Firestore where filters.", objectSchema(map[string]any{
			"path": stringProp("Collection path."),
			"filters": map[string]any{
				"type": "array",
				"items": objectSchema(map[string]any{
					"field": stringProp("Field path."),
					"op":    enumProp("Firestore operator.", []string{"==", "<", "<=", ">", ">=", "!=", "array-contains", "array-contains-any", "in", "not-in"}),
					"value": map[string]any{"description": "JSON value to compare against."},
				}, []string{"field", "op", "value"}),
			},
			"limit":     numberProp("Maximum documents to return. Defaults to 20, max 200."),
			"orderBy":   stringProp("Optional field name to order by."),
			"direction": enumProp("asc or desc. Defaults to asc.", []string{"asc", "desc"}),
		}, []string{"path"})),
		tool("firestore_query_collection_group", "Query every Firestore collection with the same ID. Returns matching documents or an exact server-side count.", objectSchema(map[string]any{
			"collectionId": stringProp("Collection ID only, e.g. minutes. Do not pass a slash-separated path."),
			"filters": map[string]any{
				"type": "array",
				"items": objectSchema(map[string]any{
					"field": stringProp("Field path."),
					"op":    enumProp("Firestore operator.", []string{"==", "<", "<=", ">", ">=", "!=", "array-contains", "array-contains-any", "in", "not-in"}),
					"value": map[string]any{"description": "JSON value to compare against."},
				}, []string{"field", "op", "value"}),
			},
			"resultMode": enumProp("Return matching documents or an exact server-side count. Defaults to documents.", []string{"documents", "count"}),
			"limit":      numberProp("Maximum documents to return in documents mode. Defaults to 20, max 200."),
			"orderBy":    stringProp("Optional field name to order by in documents mode."),
			"direction":  enumProp("asc or desc in documents mode. Defaults to asc.", []string{"asc", "desc"}),
			"select": map[string]any{
				"type":        "array",
				"description": "Optional field paths to return in documents mode. Omit to return all fields.",
				"items":       map[string]any{"type": "string"},
				"maxItems":    50,
			},
		}, []string{"collectionId"})),
		tool("firestore_list_subcollections", "List subcollections under a document.", objectSchema(map[string]any{
			"path": stringProp("Document path."),
		}, []string{"path"})),
		tool("firestore_set_document", "Create or replace a document. Disabled unless --allow-writes is enabled.", objectSchema(map[string]any{
			"path":  stringProp("Document path."),
			"data":  map[string]any{"type": "object", "description": "Document data."},
			"merge": map[string]any{"type": "boolean", "description": "Merge into existing document instead of replacing."},
		}, []string{"path", "data"})),
		tool("firestore_update_document", "Update specific fields on a document. Disabled unless --allow-writes is enabled.", objectSchema(map[string]any{
			"path": stringProp("Document path."),
			"data": map[string]any{"type": "object", "description": "Field/value map to update."},
		}, []string{"path", "data"})),
		tool("firestore_delete_document", "Delete a document. Disabled unless --allow-writes is enabled.", objectSchema(map[string]any{
			"path": stringProp("Document path."),
		}, []string{"path"})),

		tool("storage_resolve_default_bucket", "Find the default Firebase Storage bucket. Uses configured --bucket first, then tries PROJECT_ID.firebasestorage.app and PROJECT_ID.appspot.com.", objectSchema(map[string]any{}, nil)),
		tool("storage_list_buckets", "List Cloud Storage buckets in the Firebase/GCP project.", objectSchema(map[string]any{
			"limit": numberProp("Maximum buckets to return. Defaults to 50, max 200."),
		}, nil)),
		tool("storage_get_bucket_metadata", "Read metadata for a Storage bucket. Bucket defaults to resolved Firebase Storage bucket.", objectSchema(map[string]any{
			"bucket": stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
		}, nil)),
		tool("storage_list_objects", "List objects/files in a Storage bucket.", objectSchema(map[string]any{
			"bucket":    stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"prefix":    stringProp("Optional object prefix/folder path."),
			"delimiter": stringProp("Optional delimiter, usually '/' to emulate folders."),
			"limit":     numberProp("Maximum objects/prefixes to return. Defaults to 50, max 500."),
		}, nil)),
		tool("storage_get_object_metadata", "Read metadata for one Storage object/file.", objectSchema(map[string]any{
			"bucket": stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"object": stringProp("Object/file path inside the bucket."),
		}, []string{"object"})),
		tool("storage_read_object", "Read a small Storage object into the MCP response. Text is returned as text; binary is returned as base64.", objectSchema(map[string]any{
			"bucket":   stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"object":   stringProp("Object/file path inside the bucket."),
			"maxBytes": numberProp("Maximum bytes to read. Defaults to 262144, max 5242880."),
			"encoding": enumProp("auto, text, or base64. Defaults to auto.", []string{"auto", "text", "base64"}),
		}, []string{"object"})),
		tool("storage_download_object", "Download a Storage object to a local file path. Disabled unless --allow-local-writes is enabled.", objectSchema(map[string]any{
			"bucket":    stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"object":    stringProp("Object/file path inside the bucket."),
			"localPath": stringProp("Absolute or workspace-relative local file path to write."),
		}, []string{"object", "localPath"})),
		tool("storage_create_signed_url", "Create a temporary signed GET URL for a Storage object using the service account private key.", objectSchema(map[string]any{
			"bucket":       stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"object":       stringProp("Object/file path inside the bucket."),
			"expiresInSec": numberProp("Seconds until expiration. Defaults to 900, max 86400."),
		}, []string{"object"})),
		tool("storage_upload_text", "Upload text to a Storage object. Disabled unless --allow-writes is enabled.", objectSchema(map[string]any{
			"bucket":      stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"object":      stringProp("Object/file path inside the bucket."),
			"text":        stringProp("Text content to upload."),
			"contentType": stringProp("Optional content type. Defaults to text/plain; charset=utf-8."),
		}, []string{"object", "text"})),
		tool("storage_upload_file", "Upload a local file to a Storage object. Disabled unless --allow-writes is enabled.", objectSchema(map[string]any{
			"bucket":      stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"object":      stringProp("Object/file path inside the bucket."),
			"localPath":   stringProp("Absolute or workspace-relative local file path to upload."),
			"contentType": stringProp("Optional content type."),
		}, []string{"object", "localPath"})),
		tool("storage_delete_object", "Delete a Storage object. Disabled unless --allow-writes is enabled.", objectSchema(map[string]any{
			"bucket": stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"object": stringProp("Object/file path inside the bucket."),
		}, []string{"object"})),
		tool("storage_update_object_metadata", "Update custom metadata/content metadata on a Storage object. Disabled unless --allow-writes is enabled.", objectSchema(map[string]any{
			"bucket":       stringProp("Optional bucket name. If omitted, uses the resolved default Firebase Storage bucket."),
			"object":       stringProp("Object/file path inside the bucket."),
			"contentType":  stringProp("Optional new content type."),
			"cacheControl": stringProp("Optional new Cache-Control value."),
			"metadata":     map[string]any{"type": "object", "description": "Optional custom metadata map."},
		}, []string{"object"})),
	}
}

func tool(name string, description string, inputSchema map[string]any) map[string]any {
	return map[string]any{"name": name, "description": description, "inputSchema": inputSchema}
}

func objectSchema(properties map[string]any, required []string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

func stringProp(description string) map[string]any {
	return map[string]any{"type": "string", "description": description}
}

func numberProp(description string) map[string]any {
	return map[string]any{"type": "number", "description": description}
}

func enumProp(description string, values []string) map[string]any {
	return map[string]any{"type": "string", "enum": values, "description": description}
}

func callTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	st, err := getState(ctx)
	if err != nil {
		return "", err
	}
	if err := toolPermissionError(name, st.allowWrites, st.allowLocalWrites); err != nil {
		return "", err
	}

	switch name {
	case "firebase_get_status":
		return firebaseStatus(ctx, st)
	case "firestore_get_document":
		var a struct {
			Path string `json:"path"`
		}
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return getDocument(ctx, st.db, a.Path)
	case "firestore_list_collection":
		var a listCollectionArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return listCollection(ctx, st.db, a)
	case "firestore_query_collection":
		var a queryCollectionArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return queryCollection(ctx, st.db, a)
	case "firestore_query_collection_group":
		var a queryCollectionGroupArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return queryCollectionGroup(ctx, st.db, a)
	case "firestore_list_subcollections":
		var a struct {
			Path string `json:"path"`
		}
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return listSubcollections(ctx, st.db, a.Path)
	case "firestore_set_document":
		var a writeDocumentArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return setDocument(ctx, st.db, a)
	case "firestore_update_document":
		var a writeDocumentArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return updateDocument(ctx, st.db, a)
	case "firestore_delete_document":
		var a struct {
			Path string `json:"path"`
		}
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return deleteDocument(ctx, st.db, a.Path)
	case "storage_resolve_default_bucket":
		bucket, err := resolveDefaultBucket(ctx, st)
		if err != nil {
			return "", err
		}
		return pretty(map[string]any{"bucket": bucket})
	case "storage_list_buckets":
		var a struct {
			Limit int `json:"limit"`
		}
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageListBuckets(ctx, st, a.Limit)
	case "storage_get_bucket_metadata":
		var a struct {
			Bucket string `json:"bucket"`
		}
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageGetBucketMetadata(ctx, st, a.Bucket)
	case "storage_list_objects":
		var a storageListObjectsArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageListObjects(ctx, st, a)
	case "storage_get_object_metadata":
		var a storageObjectArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageGetObjectMetadata(ctx, st, a)
	case "storage_read_object":
		var a storageReadObjectArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageReadObject(ctx, st, a)
	case "storage_download_object":
		var a storageDownloadObjectArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageDownloadObject(ctx, st, a)
	case "storage_create_signed_url":
		var a storageSignedURLArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageCreateSignedURL(ctx, st, a)
	case "storage_upload_text":
		var a storageUploadTextArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageUploadText(ctx, st, a)
	case "storage_upload_file":
		var a storageUploadFileArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageUploadFile(ctx, st, a)
	case "storage_delete_object":
		var a storageObjectArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageDeleteObject(ctx, st, a)
	case "storage_update_object_metadata":
		var a storageUpdateMetadataArgs
		if err := parseArgs(args, &a); err != nil {
			return "", err
		}
		return storageUpdateObjectMetadata(ctx, st, a)
	default:
		return "", fmt.Errorf("unknown tool: %s", name)
	}
}

var firebaseMutationTools = map[string]struct{}{
	"firestore_set_document":         {},
	"firestore_update_document":      {},
	"firestore_delete_document":      {},
	"storage_upload_text":            {},
	"storage_upload_file":            {},
	"storage_delete_object":          {},
	"storage_update_object_metadata": {},
}

var localMutationTools = map[string]struct{}{
	"storage_download_object": {},
}

func toolPermissionError(name string, allowWrites bool, allowLocalWrites bool) error {
	if _, mutatesFirebase := firebaseMutationTools[name]; mutatesFirebase && !allowWrites {
		return writesDisabled()
	}
	if _, writesLocalFiles := localMutationTools[name]; writesLocalFiles && !allowLocalWrites {
		return localWritesDisabled()
	}
	return nil
}

func writesDisabled() error {
	return errors.New("writes are disabled; add --allow-writes to the MCP server arguments to enable")
}

func localWritesDisabled() error {
	return errors.New("local file writes are disabled; add --allow-local-writes to the MCP server arguments to enable downloads")
}

func parseArgs(args json.RawMessage, target any) error {
	if len(args) == 0 || string(args) == "null" {
		args = []byte("{}")
	}
	return json.Unmarshal(args, target)
}

type listCollectionArgs struct {
	Path      string `json:"path"`
	Limit     int    `json:"limit"`
	OrderBy   string `json:"orderBy"`
	Direction string `json:"direction"`
}

type queryFilter struct {
	Field string `json:"field"`
	Op    string `json:"op"`
	Value any    `json:"value"`
}

type queryCollectionArgs struct {
	Path      string        `json:"path"`
	Filters   []queryFilter `json:"filters"`
	Limit     int           `json:"limit"`
	OrderBy   string        `json:"orderBy"`
	Direction string        `json:"direction"`
}

type queryCollectionGroupArgs struct {
	CollectionID string        `json:"collectionId"`
	Filters      []queryFilter `json:"filters"`
	ResultMode   string        `json:"resultMode"`
	Limit        int           `json:"limit"`
	OrderBy      string        `json:"orderBy"`
	Direction    string        `json:"direction"`
	Select       []string      `json:"select"`
}

type writeDocumentArgs struct {
	Path  string         `json:"path"`
	Data  map[string]any `json:"data"`
	Merge bool           `json:"merge"`
}

type storageListObjectsArgs struct {
	Bucket    string `json:"bucket"`
	Prefix    string `json:"prefix"`
	Delimiter string `json:"delimiter"`
	Limit     int    `json:"limit"`
}

type storageObjectArgs struct {
	Bucket string `json:"bucket"`
	Object string `json:"object"`
}

type storageReadObjectArgs struct {
	Bucket   string `json:"bucket"`
	Object   string `json:"object"`
	MaxBytes int64  `json:"maxBytes"`
	Encoding string `json:"encoding"`
}

type storageDownloadObjectArgs struct {
	Bucket    string `json:"bucket"`
	Object    string `json:"object"`
	LocalPath string `json:"localPath"`
}

type storageSignedURLArgs struct {
	Bucket       string `json:"bucket"`
	Object       string `json:"object"`
	ExpiresInSec int64  `json:"expiresInSec"`
}

type storageUploadTextArgs struct {
	Bucket      string `json:"bucket"`
	Object      string `json:"object"`
	Text        string `json:"text"`
	ContentType string `json:"contentType"`
}

type storageUploadFileArgs struct {
	Bucket      string `json:"bucket"`
	Object      string `json:"object"`
	LocalPath   string `json:"localPath"`
	ContentType string `json:"contentType"`
}

type storageUpdateMetadataArgs struct {
	Bucket       string            `json:"bucket"`
	Object       string            `json:"object"`
	ContentType  string            `json:"contentType"`
	CacheControl string            `json:"cacheControl"`
	Metadata     map[string]string `json:"metadata"`
}

func firebaseStatus(ctx context.Context, st *appState) (string, error) {
	bucket, err := resolveDefaultBucket(ctx, st)
	status := map[string]any{
		"projectId":           st.projectID,
		"credentialMode":      st.credentialMode,
		"serviceAccountEmail": st.serviceAccount.ClientEmail,
		"writesEnabled":       st.allowWrites,
		"localWritesEnabled":  st.allowLocalWrites,
	}
	if st.keyPath != "" {
		status["serviceAccountPath"] = st.keyPath
	}
	if err != nil {
		status["defaultStorageBucketError"] = err.Error()
	} else {
		status["defaultStorageBucket"] = bucket
	}
	return pretty(status)
}

func getDocument(ctx context.Context, db *firestore.Client, path string) (string, error) {
	path = cleanPath(path)
	if path == "" {
		return "", errors.New("path is required")
	}
	doc, err := db.Doc(path).Get(ctx)
	if err != nil {
		return "", err
	}
	return pretty(map[string]any{"path": doc.Ref.Path, "exists": doc.Exists(), "data": sanitize(doc.Data())})
}

func listCollection(ctx context.Context, db *firestore.Client, a listCollectionArgs) (string, error) {
	path := cleanPath(a.Path)
	if path == "" {
		return "", errors.New("path is required")
	}
	limit := clampInt(a.Limit, 20, 200)
	q := db.Collection(path).Limit(limit)
	if a.OrderBy != "" {
		q = q.OrderBy(a.OrderBy, direction(a.Direction))
	}
	return runDocuments(ctx, q.Documents(ctx))
}

func queryCollection(ctx context.Context, db *firestore.Client, a queryCollectionArgs) (string, error) {
	path := cleanPath(a.Path)
	if path == "" {
		return "", errors.New("path is required")
	}
	q := db.Collection(path).Query
	for _, filter := range a.Filters {
		if filter.Field == "" || filter.Op == "" {
			return "", errors.New("filter field and op are required")
		}
		q = q.Where(filter.Field, filter.Op, filter.Value)
	}
	if a.OrderBy != "" {
		q = q.OrderBy(a.OrderBy, direction(a.Direction))
	}
	q = q.Limit(clampInt(a.Limit, 20, 200))
	return runDocuments(ctx, q.Documents(ctx))
}

func queryCollectionGroup(ctx context.Context, db *firestore.Client, a queryCollectionGroupArgs) (string, error) {
	collectionID := strings.TrimSpace(a.CollectionID)
	if collectionID == "" {
		return "", errors.New("collectionId is required")
	}
	if strings.ContainsAny(collectionID, "/\\") {
		return "", errors.New("collectionId must be one collection ID, not a path")
	}

	mode := strings.ToLower(strings.TrimSpace(a.ResultMode))
	if mode == "" {
		mode = "documents"
	}
	if mode != "documents" && mode != "count" {
		return "", errors.New("resultMode must be documents or count")
	}

	q := db.CollectionGroup(collectionID).Query
	for _, filter := range a.Filters {
		if filter.Field == "" || filter.Op == "" {
			return "", errors.New("filter field and op are required")
		}
		q = q.Where(filter.Field, filter.Op, filter.Value)
	}
	if mode == "count" {
		if a.Limit != 0 || a.OrderBy != "" || a.Direction != "" || len(a.Select) != 0 {
			return "", errors.New("limit, orderBy, direction, and select apply only when resultMode is documents")
		}
		count, err := countDocuments(ctx, q)
		if err != nil {
			return "", err
		}
		return pretty(map[string]any{"collectionId": collectionID, "count": count})
	}
	if len(a.Select) > 50 {
		return "", errors.New("select accepts at most 50 field paths")
	}
	if len(a.Select) != 0 {
		q = q.Select(a.Select...)
	}
	if a.OrderBy != "" {
		q = q.OrderBy(a.OrderBy, direction(a.Direction))
	}
	q = q.Limit(clampInt(a.Limit, 20, 200))
	return runDocuments(ctx, q.Documents(ctx))
}

func countDocuments(ctx context.Context, q firestore.Query) (int64, error) {
	const countAlias = "count"
	result, err := q.NewAggregationQuery().WithCount(countAlias).Get(ctx)
	if err != nil {
		return 0, err
	}
	return countFromAggregationResult(result, countAlias)
}

func countFromAggregationResult(result firestore.AggregationResult, alias string) (int64, error) {
	value, ok := result[alias].(*firestorepb.Value)
	if !ok {
		return 0, errors.New("Firestore count response did not contain an integer count")
	}
	integer, ok := value.ValueType.(*firestorepb.Value_IntegerValue)
	if !ok {
		return 0, errors.New("Firestore count response did not contain an integer count")
	}
	return integer.IntegerValue, nil
}

func listSubcollections(ctx context.Context, db *firestore.Client, path string) (string, error) {
	path = cleanPath(path)
	if path == "" {
		return "", errors.New("path is required")
	}
	iter := db.Doc(path).Collections(ctx)
	items := []map[string]any{}
	for {
		coll, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return "", err
		}
		items = append(items, map[string]any{"id": coll.ID, "path": coll.Path})
	}
	return pretty(map[string]any{"documentPath": path, "collections": items})
}

func setDocument(ctx context.Context, db *firestore.Client, a writeDocumentArgs) (string, error) {
	path := cleanPath(a.Path)
	if path == "" {
		return "", errors.New("path is required")
	}
	if a.Data == nil {
		return "", errors.New("data is required")
	}
	if a.Merge {
		_, err := db.Doc(path).Set(ctx, a.Data, firestore.MergeAll)
		if err != nil {
			return "", err
		}
	} else {
		_, err := db.Doc(path).Set(ctx, a.Data)
		if err != nil {
			return "", err
		}
	}
	return pretty(map[string]any{"ok": true, "path": path, "operation": "set", "merge": a.Merge})
}

func updateDocument(ctx context.Context, db *firestore.Client, a writeDocumentArgs) (string, error) {
	path := cleanPath(a.Path)
	if path == "" {
		return "", errors.New("path is required")
	}
	if a.Data == nil {
		return "", errors.New("data is required")
	}
	updates := make([]firestore.Update, 0, len(a.Data))
	for key, value := range a.Data {
		updates = append(updates, firestore.Update{Path: key, Value: value})
	}
	_, err := db.Doc(path).Update(ctx, updates)
	if err != nil {
		return "", err
	}
	return pretty(map[string]any{"ok": true, "path": path, "operation": "update"})
}

func deleteDocument(ctx context.Context, db *firestore.Client, path string) (string, error) {
	path = cleanPath(path)
	if path == "" {
		return "", errors.New("path is required")
	}
	_, err := db.Doc(path).Delete(ctx)
	if err != nil {
		return "", err
	}
	return pretty(map[string]any{"ok": true, "path": path, "operation": "delete"})
}

func runDocuments(ctx context.Context, iter *firestore.DocumentIterator) (string, error) {
	items := []map[string]any{}
	for {
		doc, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return "", err
		}
		items = append(items, map[string]any{"path": doc.Ref.Path, "id": doc.Ref.ID, "data": sanitize(doc.Data())})
	}
	return pretty(map[string]any{"count": len(items), "documents": items})
}

func resolveDefaultBucket(ctx context.Context, st *appState) (string, error) {
	st.defaultBucketOnce.Do(func() {
		candidates := []string{}
		if st.storageBucket != "" {
			candidates = append(candidates, cleanBucket(st.storageBucket))
		}
		candidates = append(candidates, st.projectID+".firebasestorage.app", st.projectID+".appspot.com")

		seen := map[string]bool{}
		tried := []string{}
		for _, candidate := range candidates {
			candidate = cleanBucket(candidate)
			if candidate == "" || seen[candidate] {
				continue
			}
			seen[candidate] = true
			tried = append(tried, candidate)
			if _, err := st.storage.Bucket(candidate).Attrs(ctx); err == nil {
				st.defaultBucket = candidate
				return
			}
		}
		st.defaultBucketErr = fmt.Errorf("could not resolve default Storage bucket; tried %s; pass --bucket NAME explicitly", strings.Join(tried, ", "))
	})
	if st.defaultBucketErr != nil {
		return "", st.defaultBucketErr
	}
	return st.defaultBucket, nil
}

func bucketName(ctx context.Context, st *appState, bucket string) (string, error) {
	bucket = cleanBucket(bucket)
	if bucket != "" {
		return bucket, nil
	}
	return resolveDefaultBucket(ctx, st)
}

func storageListBuckets(ctx context.Context, st *appState, limit int) (string, error) {
	limit = clampInt(limit, 50, 200)
	iter := st.storage.Buckets(ctx, st.projectID)
	buckets := []map[string]any{}
	for len(buckets) < limit {
		attrs, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return "", err
		}
		buckets = append(buckets, bucketAttrs(attrs))
	}
	return pretty(map[string]any{"projectId": st.projectID, "count": len(buckets), "buckets": buckets})
}

func storageGetBucketMetadata(ctx context.Context, st *appState, bucket string) (string, error) {
	name, err := bucketName(ctx, st, bucket)
	if err != nil {
		return "", err
	}
	attrs, err := st.storage.Bucket(name).Attrs(ctx)
	if err != nil {
		return "", err
	}
	return pretty(bucketAttrs(attrs))
}

func storageListObjects(ctx context.Context, st *appState, a storageListObjectsArgs) (string, error) {
	name, err := bucketName(ctx, st, a.Bucket)
	if err != nil {
		return "", err
	}
	limit := clampInt(a.Limit, 50, 500)
	query := &gcs.Query{Prefix: cleanObject(a.Prefix), Delimiter: a.Delimiter}
	iter := st.storage.Bucket(name).Objects(ctx, query)
	objects := []map[string]any{}
	prefixes := []string{}
	for len(objects)+len(prefixes) < limit {
		attrs, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return "", err
		}
		if attrs.Prefix != "" {
			prefixes = append(prefixes, attrs.Prefix)
			continue
		}
		objects = append(objects, objectAttrs(attrs))
	}
	return pretty(map[string]any{"bucket": name, "prefix": query.Prefix, "delimiter": query.Delimiter, "objectCount": len(objects), "prefixCount": len(prefixes), "prefixes": prefixes, "objects": objects})
}

func storageGetObjectMetadata(ctx context.Context, st *appState, a storageObjectArgs) (string, error) {
	name, object, err := bucketAndObject(ctx, st, a.Bucket, a.Object)
	if err != nil {
		return "", err
	}
	attrs, err := st.storage.Bucket(name).Object(object).Attrs(ctx)
	if err != nil {
		return "", err
	}
	return pretty(objectAttrs(attrs))
}

func storageReadObject(ctx context.Context, st *appState, a storageReadObjectArgs) (string, error) {
	name, object, err := bucketAndObject(ctx, st, a.Bucket, a.Object)
	if err != nil {
		return "", err
	}
	max := a.MaxBytes
	if max <= 0 {
		max = defaultReadBytes
	}
	if max > maxReadBytes {
		max = maxReadBytes
	}

	reader, err := st.storage.Bucket(name).Object(object).NewReader(ctx)
	if err != nil {
		return "", err
	}
	defer reader.Close()

	data, err := io.ReadAll(io.LimitReader(reader, max+1))
	if err != nil {
		return "", err
	}
	truncated := int64(len(data)) > max
	if truncated {
		data = data[:max]
	}

	encoding := strings.ToLower(firstNonEmpty(a.Encoding, "auto"))
	result := map[string]any{"bucket": name, "object": object, "bytesRead": len(data), "truncated": truncated}
	switch encoding {
	case "base64":
		result["encoding"] = "base64"
		result["content"] = base64.StdEncoding.EncodeToString(data)
	case "text":
		if !utf8.Valid(data) {
			return "", errors.New("object content is not valid UTF-8; use encoding=base64 or storage_download_object")
		}
		result["encoding"] = "text"
		result["content"] = string(data)
	case "auto", "":
		if utf8.Valid(data) {
			result["encoding"] = "text"
			result["content"] = string(data)
		} else {
			result["encoding"] = "base64"
			result["content"] = base64.StdEncoding.EncodeToString(data)
		}
	default:
		return "", errors.New("encoding must be auto, text, or base64")
	}
	return pretty(result)
}

func storageDownloadObject(ctx context.Context, st *appState, a storageDownloadObjectArgs) (string, error) {
	name, object, err := bucketAndObject(ctx, st, a.Bucket, a.Object)
	if err != nil {
		return "", err
	}
	localPath := strings.TrimSpace(a.LocalPath)
	if localPath == "" {
		return "", errors.New("localPath is required")
	}

	reader, err := st.storage.Bucket(name).Object(object).NewReader(ctx)
	if err != nil {
		return "", err
	}
	defer reader.Close()

	if err := os.MkdirAll(filepath.Dir(localPath), 0755); err != nil {
		return "", err
	}
	file, err := os.Create(localPath)
	if err != nil {
		return "", err
	}
	written, copyErr := io.Copy(file, reader)
	closeErr := file.Close()
	if copyErr != nil {
		return "", copyErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return pretty(map[string]any{"ok": true, "bucket": name, "object": object, "localPath": localPath, "bytesWritten": written})
}

func storageCreateSignedURL(ctx context.Context, st *appState, a storageSignedURLArgs) (string, error) {
	name, object, err := bucketAndObject(ctx, st, a.Bucket, a.Object)
	if err != nil {
		return "", err
	}
	if st.serviceAccount.PrivateKey == "" || st.serviceAccount.ClientEmail == "" {
		return "", errors.New("signed URLs require service-account credentials containing a private key; start the server with --credentials PATH")
	}
	expires := a.ExpiresInSec
	if expires <= 0 {
		expires = 900
	}
	if expires > 86400 {
		expires = 86400
	}
	url, err := gcs.SignedURL(name, object, &gcs.SignedURLOptions{
		GoogleAccessID: st.serviceAccount.ClientEmail,
		PrivateKey:     []byte(st.serviceAccount.PrivateKey),
		Method:         "GET",
		Expires:        time.Now().Add(time.Duration(expires) * time.Second),
	})
	if err != nil {
		return "", err
	}
	return pretty(map[string]any{"bucket": name, "object": object, "expiresInSec": expires, "url": url})
}

func storageUploadText(ctx context.Context, st *appState, a storageUploadTextArgs) (string, error) {
	name, object, err := bucketAndObject(ctx, st, a.Bucket, a.Object)
	if err != nil {
		return "", err
	}
	contentType := firstNonEmpty(a.ContentType, "text/plain; charset=utf-8")
	writer := st.storage.Bucket(name).Object(object).NewWriter(ctx)
	writer.ContentType = contentType
	written, writeErr := io.Copy(writer, strings.NewReader(a.Text))
	closeErr := writer.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return pretty(map[string]any{"ok": true, "bucket": name, "object": object, "bytesWritten": written, "contentType": contentType})
}

func storageUploadFile(ctx context.Context, st *appState, a storageUploadFileArgs) (string, error) {
	name, object, err := bucketAndObject(ctx, st, a.Bucket, a.Object)
	if err != nil {
		return "", err
	}
	localPath := strings.TrimSpace(a.LocalPath)
	if localPath == "" {
		return "", errors.New("localPath is required")
	}
	file, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer file.Close()
	writer := st.storage.Bucket(name).Object(object).NewWriter(ctx)
	if a.ContentType != "" {
		writer.ContentType = a.ContentType
	}
	written, writeErr := io.Copy(writer, file)
	closeErr := writer.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	return pretty(map[string]any{"ok": true, "bucket": name, "object": object, "localPath": localPath, "bytesWritten": written, "contentType": a.ContentType})
}

func storageDeleteObject(ctx context.Context, st *appState, a storageObjectArgs) (string, error) {
	name, object, err := bucketAndObject(ctx, st, a.Bucket, a.Object)
	if err != nil {
		return "", err
	}
	if err := st.storage.Bucket(name).Object(object).Delete(ctx); err != nil {
		return "", err
	}
	return pretty(map[string]any{"ok": true, "bucket": name, "object": object, "operation": "delete"})
}

func storageUpdateObjectMetadata(ctx context.Context, st *appState, a storageUpdateMetadataArgs) (string, error) {
	name, object, err := bucketAndObject(ctx, st, a.Bucket, a.Object)
	if err != nil {
		return "", err
	}
	update := gcs.ObjectAttrsToUpdate{}
	if a.ContentType != "" {
		update.ContentType = a.ContentType
	}
	if a.CacheControl != "" {
		update.CacheControl = a.CacheControl
	}
	if a.Metadata != nil {
		update.Metadata = a.Metadata
	}
	attrs, err := st.storage.Bucket(name).Object(object).Update(ctx, update)
	if err != nil {
		return "", err
	}
	return pretty(map[string]any{"ok": true, "object": objectAttrs(attrs)})
}

func bucketAndObject(ctx context.Context, st *appState, bucket string, object string) (string, string, error) {
	name, err := bucketName(ctx, st, bucket)
	if err != nil {
		return "", "", err
	}
	object = cleanObject(object)
	if object == "" {
		return "", "", errors.New("object is required")
	}
	return name, object, nil
}

func cleanPath(path string) string {
	return strings.Trim(strings.ReplaceAll(path, "\\", "/"), "/ ")
}

func cleanObject(path string) string {
	return strings.Trim(strings.ReplaceAll(path, "\\", "/"), "/ ")
}

func cleanBucket(bucket string) string {
	bucket = strings.TrimSpace(bucket)
	bucket = strings.TrimPrefix(bucket, "gs://")
	bucket = strings.Trim(bucket, "/")
	return bucket
}

func clampInt(value int, defaultValue int, maxValue int) int {
	if value <= 0 {
		return defaultValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func direction(value string) firestore.Direction {
	if strings.EqualFold(value, "desc") {
		return firestore.Desc
	}
	return firestore.Asc
}

func bucketAttrs(attrs *gcs.BucketAttrs) map[string]any {
	if attrs == nil {
		return nil
	}
	return map[string]any{
		"name":                     attrs.Name,
		"location":                 attrs.Location,
		"storageClass":             attrs.StorageClass,
		"timeCreated":              attrs.Created.Format(time.RFC3339Nano),
		"updated":                  attrs.Updated.Format(time.RFC3339Nano),
		"versioningEnabled":        attrs.VersioningEnabled,
		"uniformBucketLevelAccess": attrs.UniformBucketLevelAccess.Enabled,
		"labels":                   attrs.Labels,
		"retentionPolicy":          sanitize(attrs.RetentionPolicy),
	}
}

func objectAttrs(attrs *gcs.ObjectAttrs) map[string]any {
	if attrs == nil {
		return nil
	}
	return map[string]any{
		"bucket":         attrs.Bucket,
		"name":           attrs.Name,
		"size":           attrs.Size,
		"contentType":    attrs.ContentType,
		"cacheControl":   attrs.CacheControl,
		"md5":            base64.StdEncoding.EncodeToString(attrs.MD5),
		"crc32c":         attrs.CRC32C,
		"etag":           attrs.Etag,
		"generation":     attrs.Generation,
		"metageneration": attrs.Metageneration,
		"created":        attrs.Created.Format(time.RFC3339Nano),
		"updated":        attrs.Updated.Format(time.RFC3339Nano),
		"deleted":        attrs.Deleted.Format(time.RFC3339Nano),
		"metadata":       attrs.Metadata,
	}
}

func pretty(value any) (string, error) {
	bytes, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return "", err
	}
	return string(bytes), nil
}

func sanitize(value any) any {
	switch v := value.(type) {
	case nil:
		return nil
	case time.Time:
		return v.Format(time.RFC3339Nano)
	case *firestore.DocumentRef:
		if v == nil {
			return nil
		}
		return map[string]any{"path": v.Path, "id": v.ID}
	case firestore.DocumentRef:
		return map[string]any{"path": v.Path, "id": v.ID}
	case map[string]any:
		out := map[string]any{}
		for key, item := range v {
			out[key] = sanitize(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sanitize(item)
		}
		return out
	default:
		bytes, err := json.Marshal(v)
		if err == nil {
			var decoded any
			if json.Unmarshal(bytes, &decoded) == nil {
				return decoded
			}
		}
		return fmt.Sprintf("%v", v)
	}
}
