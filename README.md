# Firebase Admin MCP

A fast local Model Context Protocol (MCP) server for Firestore and Cloud Storage, written in Go.

It talks directly to Firebase through the Firebase Admin SDK and Google Cloud client libraries. It does not require `firebase-tools mcp`, the Google MCP gateway, Gemini in Firebase, or `mcp.googleapis.com/tools.call`.

## Quick start

### 1. Install

Clone the repository and build with Go 1.25 or newer:

```powershell
gh repo clone inwake/firebase-admin-mcp
Set-Location firebase-admin-mcp
go build `
  -o firebase-admin-mcp.exe `
  .
```

Or install it directly with Go:

```powershell
go install github.com/inwake/firebase-admin-mcp@latest
```

### 2. Connect your MCP client

Use an absolute executable path. For a local service-account file, this is the complete configuration:

```json
{
  "mcpServers": {
    "firebase-admin": {
      "command": "C:\\path\\to\\firebase-admin-mcp.exe",
      "args": [
        "--credentials",
        "C:\\path\\to\\service-account.json"
      ]
    }
  }
}
```

The project ID is read from the service-account file. The default Storage bucket is detected automatically. Firebase mutations and local file downloads are disabled by default.

To enable mutations, add the explicit safety switch:

```json
"args": [
  "--credentials",
  "C:\\path\\to\\service-account.json",
  "--allow-writes"
]
```

## Configuration

Run `firebase-admin-mcp --help` to see the startup options.

| Option | Purpose | Default |
|---|---|---|
| `--credentials PATH` | Service-account JSON file | Application Default Credentials |
| `--project ID` | Firebase/Google Cloud project | Detected from credentials |
| `--bucket NAME` | Default Cloud Storage bucket | Probes `<project>.firebasestorage.app`, then `<project>.appspot.com` |
| `--allow-writes` | Enables Firestore and Storage mutations | Off |
| `--allow-local-writes` | Lets download tools create or replace local files | Off |

Command-line options take precedence over environment fallbacks.

### Application Default Credentials

If Application Default Credentials (ADC) are already configured, omit `--credentials` entirely. For local development:

```powershell
gcloud auth application-default login
```

Some user ADC configurations do not identify the Firebase project. In that case, add:

```json
"args": ["--project", "your-project-id"]
```

On Google Cloud infrastructure with an attached service account, the server can normally run with no arguments.

### Environment compatibility

Environment variables remain supported for existing installations and automated deployments:

| Variable | Equivalent |
|---|---|
| `SERVICE_ACCOUNT_KEY_PATH` | `--credentials` |
| `FIREBASE_PROJECT_ID` | `--project` |
| `FIREBASE_STORAGE_BUCKET` | `--bucket` |
| `FIREBASE_MCP_ALLOW_WRITES=1` | `--allow-writes` |
| `FIREBASE_MCP_ALLOW_LOCAL_WRITES=1` | `--allow-local-writes` |

The standard Google variables `GOOGLE_APPLICATION_CREDENTIALS`, `GOOGLE_CLOUD_PROJECT`, and `GCLOUD_PROJECT` are honored through ADC/project discovery. `GOOGLE_CLOUD_STORAGE_BUCKET` and `GCS_BUCKET` remain accepted bucket fallbacks.

## Tools

General:

- `firebase_get_status`

Firestore reads:

- `firestore_get_document`
- `firestore_list_collection`
- `firestore_query_collection`
- `firestore_query_collection_group`
- `firestore_list_subcollections`

`firestore_query_collection_group` queries every collection with the same ID,
regardless of its parent document. Use `resultMode: "count"` for an exact
server-side count of all documents matching the supplied filters. Firestore
does not support SQL-style grouping, so count each desired field value with a
filtered call. For example, query collection ID `minutes` with
`minuteType == "audioRecording"`, then repeat for the other minute types.

Firestore mutations (require `--allow-writes`):

- `firestore_set_document`
- `firestore_update_document`
- `firestore_delete_document`

Storage reads:

- `storage_resolve_default_bucket`
- `storage_list_buckets`
- `storage_get_bucket_metadata`
- `storage_list_objects`
- `storage_get_object_metadata`
- `storage_read_object`
- `storage_create_signed_url`

Local file operations (require `--allow-local-writes`):

- `storage_download_object`

Storage mutations (require `--allow-writes`):

- `storage_upload_text`
- `storage_upload_file`
- `storage_delete_object`
- `storage_update_object_metadata`

## Security notes

- Write and delete operations are disabled unless `--allow-writes` is explicitly present.
- Downloading an object to the local filesystem is disabled unless `--allow-local-writes` is explicitly present.
- Prefer ADC or workload identity over long-lived service-account keys where your environment supports it.
- Never commit credential JSON files. The repository `.gitignore` excludes common service-account filenames.
- Signed URLs require service-account credentials containing a private key. User credentials created by `gcloud auth application-default login` cannot sign URLs directly.

## Protocol smoke test

This verifies stdio initialization and the advertised tool catalog. It does not contact Firebase or validate credentials.

```powershell
pwsh `
  -NoProfile `
  -File .\scripts\smoke-test.ps1
```

To validate Firebase authentication and bucket access, ask your configured MCP client to call:

- `firebase_get_status`
- `storage_list_buckets`
- `storage_list_objects` with `{ "delimiter": "/" }`
