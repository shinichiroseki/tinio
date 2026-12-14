# Tinio Design

## Purpose and scope

Tinio is a small, single-process S3-compatible HTTP service backed by a local
filesystem. This document describes the current implementation for developers:
its component boundaries, request and storage flows, authentication, deployment,
and file responsibilities.

Tinio implements a useful subset of S3 with path-style addressing. It is not a
general-purpose replacement for Amazon S3: unsupported API operations return
an S3-style error rather than being emulated.

## Architecture

```mermaid
flowchart TB
    Client["S3 client<br/>External: AWS CLI, curl, SDK"]
    Browser["Browser console<br/>web/index.html, web/app.js"]
    HTTP["Go net/http listener<br/>main.go: main"]
    UIAssets["Embedded UI assets<br/>main.go: serveWebUI"]
    Auth["SigV4 verifier<br/>sigv4.go: verifyRequest"]
    Router["Path and method routing<br/>main.go: s3Handler.ServeHTTP"]
    BucketOps["Bucket operations<br/>main.go: listBuckets, handleBucket"]
    ObjectOps["Object operations<br/>main.go: listObjects, handleObject"]
    CORS["CORS configuration and preflight<br/>main.go: handleBucketCORS<br/>cors.go: handleCORSPreflight, applyCORSHeaders"]
    Versioning["Bucket versioning<br/>versioning.go: handleBucketVersioning<br/>getObjectVersion, deleteObject<br/>listObjectVersions"]
    Decoder["Streaming decoder<br/>aws_chunked.go: newAWSChunkedBody<br/>awsChunkedBody.Read"]
    Store["Filesystem store<br/>store.go: createBucket, putObject<br/>getObject, listObjects<br/>put/get/deleteBucketCORS"]
    Data["Object data files<br/>store.go: objectPaths, putObject"]
    Metadata["JSON metadata files<br/>store.go: writeAtomic"]
    VersionFiles["Archived versions and delete markers<br/>versioning.go: archiveCurrent<br/>writeDeleteMarker, promoteLatest"]
    CORSFile["CORS config file<br/>store.go: cors.xml"]
    VersioningFile["Versioning status file<br/>versioning.go: versioning.json"]
    Volume["Persistent storage<br/>main.go: S3_DATA_DIR<br/>Dockerfile: /data"]

    Client -->|"Path-style HTTP + SigV4"| HTTP
    Browser -->|"GET /ui/"| HTTP
    HTTP --> UIAssets
    Browser -->|"SigV4 bucket and object requests"| HTTP
    HTTP --> Auth
    HTTP -->|"Unauthenticated OPTIONS preflight"| CORS
    Auth --> Router
    Router --> BucketOps
    Router --> ObjectOps
    Router --> CORS
    Router --> Versioning
    ObjectOps -->|"STREAMING-UNSIGNED-PAYLOAD-TRAILER"| Decoder
    Decoder --> Store
    BucketOps --> Store
    ObjectOps --> Store
    Versioning --> Store
    Store --> Data
    Store --> Metadata
    Store --> VersionFiles
    Store --> CORSFile
    Store --> VersioningFile
    Data --> Volume
    Metadata --> Volume
    VersionFiles --> Volume
    CORSFile --> Volume
    VersioningFile --> Volume
```

### Components

- **HTTP server and router:** `main.go` reads startup configuration, initializes
  the store and `net/http` server, authenticates S3 operations, then routes
  path-style bucket, CORS, and object requests by method. `cors.go` handles
  browser preflight requests before authentication. `main.go` also serves the
  embedded static console at `/ui/`.
- **Protocol layer:** `protocol.go` validates bucket names, defines S3 XML
  response shapes, and translates internal errors into HTTP status codes and
  S3-style XML errors.
- **Authentication and body adapters:** `sigv4.go` verifies header-based
  Signature Version 4 (SigV4) and wraps request bodies for payload validation.
  `aws_chunked.go` decodes the supported AWS streaming payload form and checks
  its CRC64/NVME trailer.
- **Storage layer:** `store.go` maps bucket/key pairs to data and metadata
  files under `S3_DATA_DIR`. Object keys are represented by SHA-256-derived
  filenames; the original key is retained in metadata.
- **Versioning:** `versioning.go` implements bucket versioning on top of the
  store: the status file, version IDs, archiving of non-current versions and
  delete markers, version-aware reads and deletes, `ListObjectVersions`, and the
  `?versioning`, `?versions`, and `versionId` request handling.
- **Persistent data:** In Docker, `/data` is a volume mount point. The
  filesystem is the source of truth; there is no separate database or index
  service.

### Supported request surface

| Request | Behavior |
| --- | --- |
| `GET /` | List buckets |
| `PUT /{bucket}` | Create a bucket |
| `HEAD /{bucket}` | Check bucket existence |
| `GET /{bucket}` | List objects; List V2 is selected by `list-type=2` |
| `DELETE /{bucket}` | Delete an empty bucket |
| `PUT /{bucket}?cors` | Create or replace bucket CORS rules |
| `GET /{bucket}?cors` | Read bucket CORS rules |
| `DELETE /{bucket}?cors` | Delete bucket CORS rules |
| `PUT /{bucket}?versioning` | Enable or suspend bucket versioning |
| `GET /{bucket}?versioning` | Read the bucket versioning status |
| `GET /{bucket}?versions` | List object versions and delete markers |
| `OPTIONS /{bucket}/{key}` | Evaluate an unauthenticated browser CORS preflight |
| `PUT /{bucket}/{key}` | Create or replace an object (a new version when versioning is enabled) |
| `GET /{bucket}/{key}[?versionId=]` | Read the latest or a specific version of an object |
| `HEAD /{bucket}/{key}[?versionId=]` | Read object metadata for the latest or a specific version |
| `DELETE /{bucket}/{key}[?versionId=]` | Delete an object, add a delete marker, or permanently remove one version |
| `GET /ui/` | Serve the embedded browser console |

### Management plane

There is **no separate management plane**. Tinio has no admin API, management
UI, user database, runtime configuration endpoint, metrics endpoint, or
dedicated health endpoint.

Configuration is read from environment variables at process startup. Bucket
creation, deletion, and listing are ordinary authenticated S3 API operations
served by the same listener as object traffic. Credentials are one static
access-key/secret-key pair shared across the whole service; there are no
per-user or per-bucket permissions. Restart the process with new environment
values to change configuration.

Bucket CORS configuration is managed through the authenticated S3 `?cors`
subresource. Browser preflight `OPTIONS` requests are handled before SigV4
authentication, as browsers do not send the actual request's authorization
headers during preflight. Preflight and cross-origin response headers are
derived from the persisted rules; CORS does not grant authorization to access
bucket or object data.

Bucket versioning is likewise managed through the authenticated S3
`?versioning` subresource, stored as a small `versioning.json` file in the
bucket directory.

The browser console is static content embedded in the Go binary and served at
`/ui/`. Its JavaScript signs ordinary S3 requests in the browser with the
credentials entered by the user; the server does not introduce a second
management API or session mechanism. The secret exists only in page memory.
Uploads use SigV4's `UNSIGNED-PAYLOAD` marker so the browser can stream file
bodies without buffering them to calculate a hash. Use localhost or HTTPS
because Web Crypto is unavailable to ordinary remote HTTP origins.

The console lists objects using `ListObjectsV2` with a prefix and delimiter,
allowing navigation through virtual folders. Creating a folder writes a
zero-byte object whose key ends in `/`, the conventional S3 folder marker.
Multiple selected files are uploaded one at a time into the current or chosen
key prefix; selected downloads are fetched and initiated as separate browser
downloads rather than packaged into an archive. Files can be deleted
individually or in batches. Deleting a folder lists every key under its prefix
and issues a delete request for each object after a confirmation prompt.

For versioning, the console reads the bucket's status with `GET ?versioning`
and changes it with `PUT ?versioning`. "Show all versions" switches the listing
from `ListObjectsV2` to `?versions` (still with a prefix and `/` delimiter,
following `NextKeyMarker` and `NextVersionIdMarker`), and per-version
downloads and deletions add `versionId` to the same signed object requests.
Ordinary deletes in a versioned bucket therefore add delete markers; only the
per-version actions remove data permanently.

## Request and authentication flow

Every S3 operation passes through authentication before it reaches bucket or
object routing. The exception is browser CORS preflight: `OPTIONS` is evaluated
against the bucket's CORS rules before authentication.

```mermaid
flowchart TD
    Request["HTTP request"] --> Parse["Parse Authorization and credential scope"]
    Parse --> Time["Validate X-Amz-Date and scope"]
    Time --> Headers["Validate SignedHeaders and canonical headers"]
    Headers --> Signature["Calculate and constant-time compare SigV4"]
    Signature -->|Invalid| Reject["Return S3 XML error"]
    Signature -->|Valid| Payload{"Payload mode"}
    Payload -->|SHA-256 hex| HashReader["Attach streaming SHA-256 checker"]
    Payload -->|UNSIGNED-PAYLOAD| Pass["Pass body through"]
    Payload -->|STREAMING-UNSIGNED-PAYLOAD-TRAILER| Decoder["Attach aws-chunked decoder"]
    HashReader --> Route["Route authenticated request"]
    Pass --> Route
    Decoder --> Route
```

1. The HTTP server parses the request. Tinio uses path-style URLs such as
   `/example-bucket/path/to/object`.
2. `verifyRequest` parses the `Authorization` header and checks the credential
   scope: configured access key, configured region, service `s3`, and
   `aws4_request`.
3. Tinio requires a valid `X-Amz-Date` within 15 minutes of the server clock.
4. It validates the sorted, unique `SignedHeaders` list, requires `host`, builds
   the canonical request, derives the SigV4 signing key, and compares
   signatures in constant time. For compatibility with curl 7.76.1, a
   non-default port may be omitted from the canonical `host` value.
5. Payload handling depends on `X-Amz-Content-Sha256`:
   - A hexadecimal SHA-256 value is checked as the body is read.
   - `UNSIGNED-PAYLOAD` skips body-hash verification.
   - A missing hash is accepted only for an empty request body with no transfer
     encoding, for older curl behavior.
   - `STREAMING-UNSIGNED-PAYLOAD-TRAILER` is accepted for the supported
     `aws-chunked` plus CRC64/NVME trailer format. Tinio validates the signed
     streaming headers before installing the decoder.
6. Only after signature validation does the handler route the request and call
   the relevant bucket, listing, or object operation.

Routing uses path-style addressing only. Bucket names are validated before
being used in filesystem paths. Object keys remain logical identifiers and are
limited to 1024 bytes; keys containing NUL are rejected.

The streaming format supported here is specifically
`STREAMING-UNSIGNED-PAYLOAD-TRAILER` with
`x-amz-checksum-crc64nvme`. Signed per-chunk SigV4 payloads and other trailer
checksum algorithms are not implemented.

## Object I/O flows

### Object upload

```mermaid
sequenceDiagram
    participant C as S3 client
    participant H as HTTP handler
    participant V as SigV4 verifier
    participant D as awsChunkedBody
    participant S as Filesystem store
    participant F as Local filesystem

    C->>H: PUT /bucket/key + signed headers and body
    H->>V: verifyRequest
    V-->>H: Valid signature and body adapter installed for streaming
    H->>S: putObject with bucket key content type and body
    S->>F: Create temporary object file
    loop Stream body
        S->>D: Read decoded bytes
        D->>D: Parse chunk framing and update CRC64 NVME
        D-->>S: Object bytes
        S->>F: Write bytes and update MD5 ETag
    end
    D->>D: Check decoded length and checksum trailer
    S->>F: Sync and close temporary data
    S->>F: Rename data file
    S->>F: Atomically write metadata
    H-->>C: 200 OK with ETag
```

For regular payloads, `putObject` streams the request body directly to a
temporary file while calculating the single-part MD5 ETag. If the request has a
SHA-256 payload hash, `hashCheckingBody` reports a mismatch at end-of-stream.

For the supported streaming upload, `awsChunkedBody` reads chunk framing
incrementally, exposes only object bytes to the store, counts decoded bytes,
and calculates CRC64/NVME. It checks the declared decoded length and trailer
before returning EOF. Because the store does not rename the temporary object
until `io.Copy` finishes successfully, malformed framing or a checksum mismatch
prevents the object from being committed.

After the body validates, the store syncs and closes the temporary data file,
renames it to its hashed destination, then writes metadata through a temporary
file and rename. These operations are not a single transaction: a failure
between data and metadata publication can leave them out of sync. There is no
crash-recovery journal. In a versioned bucket the commit first archives the
version it replaces; see [Versioning](#versioning).

### Object read and delete

- **GET:** The store reads and validates the metadata record, opens the data
  file, and returns it to `main.go`, which streams it to the response with
  `io.Copy`. With `?versionId=`, the matching current or archived version is
  returned instead.
- **HEAD:** The same metadata lookup is used, but only ETag, size,
  modification-time, and content-type headers are returned.
- **DELETE:** In an unversioned bucket, data and metadata files are removed;
  deleting a missing object succeeds. In a versioned bucket a delete adds a
  delete marker, and `?versionId=` removes one version permanently.

### Bucket and listing operations

Buckets are directories beneath `S3_DATA_DIR/buckets`. Creation makes the
bucket directory and its `objects` and `metadata` subdirectories. A bucket can
be deleted only when metadata indicates it is empty and no archived version or
delete marker remains.

Listing walks the metadata tree, filters by prefix and start-after/marker,
groups keys by delimiter when requested, sorts matching entries in memory, and
then applies `max-keys` (up to 1000). The List V2 continuation token is a
URL-safe Base64 encoding of the last returned key or common prefix. It is an
implementation cursor, not a durable token bound to request parameters or a
storage snapshot.

## Versioning

Versioning follows the S3 model with three bucket states: *unversioned* (the
default), *enabled*, and *suspended*. A bucket can move from unversioned to
enabled, and between enabled and suspended, but never back to unversioned.
Each version has a version ID returned in `x-amz-version-id`. Objects written
while a bucket is unversioned or suspended have the special ID `null`; at most
one null version exists per key.

### Storage model

The existing `objects/` and `metadata/` entries keep holding the **current**
version of a key, so unversioned buckets, `ListObjectsV2`, and data written by
earlier releases need no migration. Everything else lives in a per-key
directory:

```text
versions/<first-two-hex-of-key-sha256>/<sha256-of-key>/
  <version-id>.json     version metadata (delete markers have only this file)
  <version-id>.data     version contents
```

The store maintains one invariant under a per-key lock: *if the current slot is
occupied, it holds the latest version; if it is empty, the latest version is
the newest archived delete marker, or the key does not exist.* `commitObject`,
`deleteObject`, and `promoteLatest` in `versioning.go` preserve it.

Version IDs are 32 hexadecimal characters: the creation time in nanoseconds
(forced to increase within the process) followed by 8 random bytes. They are
also used in file names, so every request value is checked against exactly this
format, or `null`, before it reaches the filesystem. Ordering between versions
uses the stored nanosecond sequence rather than the ID text.

### Operation behavior

| Operation | Unversioned | Enabled | Suspended |
| --- | --- | --- | --- |
| `PUT` | Overwrite in place | Archive the current version, then write a new version with a fresh ID | Archive the current version unless it is the null version, remove any archived null version or marker, then write the null version |
| `DELETE` without `versionId` | Remove the object | Archive the current version and add a delete marker with a fresh ID | Archive or replace the current version, remove any old null version, then add a null delete marker |
| `GET`/`HEAD` without `versionId` | Read the object | Read the current version; if the latest is a delete marker, return `404` with `x-amz-delete-marker: true` | Same as enabled |
| `GET`/`HEAD` with `versionId` | Only `null` can match | Read that version; a delete marker returns `405` | Same as enabled |
| `DELETE` with `versionId` | Remove the version permanently, then promote the newest remaining version if nothing is current | Same | Same |

Deleting a version that does not exist succeeds. After any permanent deletion,
`promoteLatest` moves the newest archived real version back into the current
slot when the current slot is empty and the newest remaining entry is not a
delete marker. This is how removing a delete marker, or the current version,
restores the previous version.

### Concurrency, listing, and failure behavior

- Mutations and reads of one key take a striped in-process `RWMutex`, selected
  by the hash of bucket and key. Uploads stream into a temporary file without
  the lock and hold it only to commit, so concurrent writers to one key produce
  distinct, correctly ordered versions.
- `ListObjectVersions` walks both `metadata/` and `versions/`, groups entries by
  key, and orders each key's entries current-first then newest-first so that
  `IsLatest` reflects the invariant even if the clock moves backwards. Paging
  uses `key-marker` and `version-id-marker`; a marker that is a common prefix
  from the previous page skips that whole prefix. Its cost grows with the total
  number of versions.
- Archiving writes the archived metadata first, then moves the data file, then
  removes the current metadata. As with plain uploads this is not a transaction,
  but each ordering leaves the data recoverable under `versions/` and avoids
  presenting a half-moved version as a good current object. Duplicate records
  caused by an interruption are resolved in favor of the current slot when
  listing.
- Version history grows without bound: there is no lifecycle expiration, MFA
  Delete, or cleanup other than explicit `versionId` deletes.

## Storage layout

For a data directory such as `/data`, Tinio stores:

```text
/data/
  buckets/
    <bucket>/
      objects/
        <first-two-hex-of-key-sha256>/
          <sha256-of-key>
      metadata/
        <first-two-hex-of-key-sha256>/
          <sha256-of-key>.json
      versions/
        <first-two-hex-of-key-sha256>/
          <sha256-of-key>/
            <version-id>.json
            <version-id>.data
      cors.xml
      versioning.json
```

The object key is not used as a path component. Both filenames derive from
SHA-256 of the key bytes, while the metadata JSON preserves the original key,
size, MD5 ETag, content type, and modification time, plus `version_id`,
`delete_marker`, and a nanosecond `seq` for versioned records. The sharding
directory keeps the number of files per directory bounded as the object count
grows. `versions/` and `versioning.json` appear only once versioning is used.

The ETag is an MD5 digest for this implementation's single-part upload path; it
is not a universal S3 integrity checksum. Streaming checksum validation is
performed separately when the request uses the supported CRC64/NVME trailer.

Bucket CORS rules are stored as an atomically replaced `cors.xml` file in the
bucket directory. The configuration is limited to 100 rules and a 64 KiB XML
request body. Allowed origins support exact matches and `*` wildcards; allowed
methods are GET, PUT, POST, DELETE, and HEAD. Requested preflight headers must
match an `AllowedHeader` rule, with case-insensitive wildcard matching.

## Runtime and deployment

- The process listens on `S3_ADDR`, default `:9000`.
- `S3_DATA_DIR` defaults to `/data`; mount persistent storage there when running
  in a container.
- `S3_ACCESS_KEY` and `S3_SECRET_KEY` are required. `S3_REGION` defaults to
  `us-east-1`.
- The HTTP server uses a 10-second header-read timeout, a 60-second idle
  timeout, and a 1 MiB maximum header size.
- The Docker build compiles a static Linux executable in a Go Alpine build
  stage, embedding the `web/` assets. The runtime stage is BusyBox, runs as
  UID/GID 65534, exposes port 9000, and declares `/data` as a volume.
- Tinio serves plain HTTP only. Put it behind a TLS-terminating reverse proxy
  when encryption in transit is required.

## Limits and consistency

- One process and one local filesystem are supported; there is no distributed
  coordination or multi-node consistency protocol.
- Writes, deletes, and reads of a single key are serialized by in-process
  striped locks (see [Versioning](#versioning)), but there is no cross-key
  transaction, and a listing during mutation sees no consistent snapshot.
  Locks do not span processes, so only one Tinio process may use a data
  directory.
- Listing cost grows with object count because metadata is walked and sorted in
  memory; version listings also walk every archived version.
- Multipart upload, ACLs, bucket policies, virtual-host-style
  addressing, presigned URLs, range and conditional requests, and most of the
  S3 API are not implemented. AWS CLI transfers that use multiple S3 multipart
  operations are therefore outside the current feature set. Versioning omits
  MFA Delete, lifecycle expiration, and `CopyObject`.
- The HTTP listener has no TLS, and the single shared credentials provide no
  identity separation or access policy.

## File guide

| File | Purpose |
| --- | --- |
| [`main.go`](./main.go) | Startup configuration, HTTP server setup, authentication entry point, path routing, and bucket/object request handlers, including `versionId` handling on object requests. |
| [`protocol.go`](./protocol.go) | Bucket-name validation, S3 error/status mapping, and XML response types for bucket and object listing. |
| [`sigv4.go`](./sigv4.go) | SigV4 parsing and verification, canonical request construction, signing-key derivation, and streamed SHA-256 body verification. |
| [`aws_chunked.go`](./aws_chunked.go) | Decoder and CRC64/NVME validation for `STREAMING-UNSIGNED-PAYLOAD-TRAILER` request bodies. |
| [`cors.go`](./cors.go) | CORS XML rule validation, origin/method/header matching, and unauthenticated browser preflight handling. |
| [`store.go`](./store.go) | Filesystem-backed buckets and objects, CORS rule persistence, atomic temporary-file writes, and current-object listing. |
| [`versioning.go`](./versioning.go) | Bucket versioning: status file, version IDs and per-key locks, archiving and promotion of versions, delete markers, version-aware reads and deletes, `ListObjectVersions`, and the `?versioning` and `?versions` handlers. |
| [`server_test.go`](./server_test.go) | Handler-level bucket/object lifecycle, prefix/delimiter listing, pagination, and failed-payload non-commit tests. |
| [`versioning_test.go`](./versioning_test.go) | Versioning configuration, version IDs, delete markers and restoration, null versions under suspension, bucket deletion with versions, version-listing pagination, and concurrent writers. |
| [`cors_test.go`](./cors_test.go) | CORS configuration CRUD, matching preflight/actual responses, and invalid or unmatched rules. |
| [`sigv4_test.go`](./sigv4_test.go) | SigV4 signing and verification tests, including empty-body curl compatibility and host-port canonicalization. |
| [`aws_chunked_test.go`](./aws_chunked_test.go) | CRC64/NVME check vector, streaming object upload, checksum failure, and malformed chunk tests. |
| [`go.mod`](./go.mod) | Go module name and minimum language/toolchain version; the project currently has no external Go dependencies. |
| [`Dockerfile`](./Dockerfile) | Multi-stage static build and non-root BusyBox runtime image. |
| [`README.md`](./README.md) | User-facing API overview, build/run instructions, Docker volume usage, configuration, and client examples. |
| [`web/index.html`](./web/index.html) | Accessible login form and browser-console layout, including the versioning controls. |
| [`web/app.js`](./web/app.js) | In-browser SigV4 signing, bucket and virtual-folder navigation, versioning status and version listings, and single or batch object upload, download, and deletion actions. |
| [`web/app.css`](./web/app.css) | Responsive styling for the browser console. |
| [`web_ui_test.go`](./web_ui_test.go) | Embedded console asset, security-header, and HTTP-method tests. |
| `DESIGN.md` | This developer-oriented architecture and implementation document. |
