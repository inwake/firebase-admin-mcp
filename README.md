# Firebase Admin Direct MCP

Tiny stdio MCP server for Cursor that talks directly to Firebase through service-account credentials.

It does **not** use `firebase-tools mcp`, Google MCP gateway, Gemini in Firebase, or `mcp.googleapis.com/tools.call`.

## What it uses

- Firestore: Firebase Admin SDK / Google Firestore client
- Storage: Cloud Storage for Firebase bucket through the Google Cloud Storage Go client

Cloud Storage for Firebase is backed by Google Cloud Storage. Firebase's Admin Storage docs say Admin SDK bucket refs work with Google Cloud Storage client libraries for upload/download/object operations.

## Tools

General:

- `firebase_get_status`

Firestore read tools:

- `firestore_get_document`
- `firestore_list_collection`
- `firestore_query_collection`
- `firestore_list_subcollections`

Firestore write tools are disabled unless `FIREBASE_MCP_ALLOW_WRITES=1`:

- `firestore_set_document`
- `firestore_update_document`
- `firestore_delete_document`

Storage read tools:

- `storage_resolve_default_bucket`
- `storage_list_buckets`
- `storage_get_bucket_metadata`
- `storage_list_objects`
- `storage_get_object_metadata`
- `storage_read_object`
- `storage_download_object`
- `storage_create_signed_url`

Storage write tools are disabled unless `FIREBASE_MCP_ALLOW_WRITES=1`:

- `storage_upload_text`
- `storage_upload_file`
- `storage_delete_object`
- `storage_update_object_metadata`

## Environment

Required:

- `SERVICE_ACCOUNT_KEY_PATH` or `GOOGLE_APPLICATION_CREDENTIALS`

Optional:

- `FIREBASE_PROJECT_ID` — otherwise read from the service account JSON.
- `FIREBASE_STORAGE_BUCKET` — recommended if the project has multiple buckets or default bucket auto-detection fails.
- `FIREBASE_MCP_ALLOW_WRITES=1` — enables Firestore and Storage writes/deletes.

Default bucket resolution:

1. `FIREBASE_STORAGE_BUCKET`, `GOOGLE_CLOUD_STORAGE_BUCKET`, or `GCS_BUCKET`
2. `PROJECT_ID.firebasestorage.app`
3. `PROJECT_ID.appspot.com`

## Build

```powershell
go mod tidy
go build -o firebase-admin-mcp-go.exe .
Test-Path .\firebase-admin-mcp-go.exe
```

## Cursor MCP config

Use absolute paths for the built exe and the service account JSON.

```json
{
  "mcpServers": {
    "firebase-admin-direct": {
      "command": "C:\\path\\to\\firebase-admin-direct-mcp\\firebase-admin-mcp-go.exe",
      "args": [],
      "env": {
        "SERVICE_ACCOUNT_KEY_PATH": "C:\\path\\to\\service-account.json",
        "FIREBASE_PROJECT_ID": "your-project-id",
        "FIREBASE_STORAGE_BUCKET": "your-project-id.firebasestorage.app",
        "FIREBASE_MCP_ALLOW_WRITES": "0"
      }
    }
  }
}
```

If the default bucket is old, use:

```json
"FIREBASE_STORAGE_BUCKET": "your-project-id.appspot.com"
```

## Smoke test

```powershell
@(
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}',
  '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'
) | .\firebase-admin-mcp-go.exe
```

Then in Cursor try:

- `firebase_get_status`
- `storage_list_buckets`
- `storage_list_objects` with `{ "delimiter": "/" }`
