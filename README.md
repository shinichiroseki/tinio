# Tinio

Tinio is a small, filesystem-backed S3-compatible server written in Go. The
final container stage uses BusyBox; the statically linked Go binary is built in
a separate stage.

For the developer-focused architecture, request flows, storage model, and
file guide, see [DESIGN.md](./DESIGN.md).

## Design and supported API

This is a small, single-process S3-compatible service for development and
lightweight deployments. It uses path-style URLs and AWS Signature Version 4
(SigV4), with `s3` as the service name.

| Request | Behavior |
| --- | --- |
| `GET /` | List buckets |
| `PUT /{bucket}` | Create a bucket |
| `HEAD /{bucket}` | Check whether a bucket exists |
| `GET /{bucket}?list-type=2` | List objects, with prefix, delimiter, pagination, and start-after support |
| `DELETE /{bucket}` | Delete an empty bucket |
| `PUT /{bucket}?cors` | Create or replace the bucket CORS rules |
| `GET /{bucket}?cors` | Read the bucket CORS rules |
| `DELETE /{bucket}?cors` | Delete the bucket CORS rules |
| `PUT /{bucket}?versioning` | Enable or suspend bucket versioning |
| `GET /{bucket}?versioning` | Read the bucket versioning status |
| `GET /{bucket}?versions` | List object versions and delete markers, with prefix, delimiter, markers, and pagination |
| `OPTIONS /{bucket}/{key}` | Evaluate a browser CORS preflight (no SigV4 required) |
| `PUT /{bucket}/{key}` | Write or replace an object (creates a new version when versioning is enabled) |
| `GET /{bucket}/{key}` | Read an object; add `?versionId=` to read a specific version |
| `HEAD /{bucket}/{key}` | Read object metadata; add `?versionId=` for a specific version |
| `DELETE /{bucket}/{key}` | Delete an object; deleting a missing key succeeds. With versioning on, adds a delete marker; with `?versionId=`, permanently removes that version |
| `GET /ui/` | Open the browser-based storage console |

Bucket CORS rules are persisted with the bucket and applied to browser
preflight (`OPTIONS`) requests and matching cross-origin responses. Configure
them with the AWS CLI:

```sh
aws s3api put-bucket-cors \
  --bucket example-bucket \
  --cors-configuration '{"CORSRules":[{"AllowedOrigins":["https://app.example.com"],"AllowedMethods":["GET","PUT"],"AllowedHeaders":["*"],"ExposeHeaders":["ETag"],"MaxAgeSeconds":300}]}' \
  --endpoint-url http://localhost:9000 \
  --region us-east-1

aws s3api get-bucket-cors \
  --bucket example-bucket \
  --endpoint-url http://localhost:9000 \
  --region us-east-1
```

Rules support `AllowedOrigin`, `AllowedMethod`, `AllowedHeader`,
`ExposeHeader`, and `MaxAgeSeconds`. CORS does not grant S3 authorization:
actual bucket and object requests still require valid SigV4 authentication.

### Bucket versioning

Versioning is configured per bucket and is off until enabled. Once enabled it
can be suspended but not switched off again, as in S3.

```sh
aws s3api put-bucket-versioning \
  --bucket example-bucket \
  --versioning-configuration Status=Enabled \
  --endpoint-url http://localhost:9000 \
  --region us-east-1

aws s3api list-object-versions \
  --bucket example-bucket \
  --endpoint-url http://localhost:9000 \
  --region us-east-1

aws s3api get-object \
  --bucket example-bucket --key report.txt --version-id <version-id> report-old.txt \
  --endpoint-url http://localhost:9000 \
  --region us-east-1
```

Behavior follows S3:

- **Enabled:** every `PUT` creates a new version and returns its ID in
  `x-amz-version-id`. A `DELETE` without a version ID creates a *delete
  marker*: the key disappears from `ListObjectsV2` and plain `GET`/`HEAD`
  return `404` with `x-amz-delete-marker: true`, but earlier versions remain.
- **Specific versions:** `GET`, `HEAD`, and `DELETE` accept `?versionId=`.
  Deleting a version (or a delete marker) removes it permanently; removing the
  newest delete marker, or the current version, makes the next newest version
  current again. Reading a delete marker by version ID returns `405`.
- **Suspended:** existing versions are kept. New writes and deletes replace the
  single *null* version (`versionId=null`) instead of adding versions.
- **Objects that existed before versioning was enabled** become the `null`
  version.
- **Bucket deletion** requires that every version and delete marker has been
  removed, not just the current objects.

Version IDs are 32 hexadecimal characters that sort by creation time on the
server clock. `ListObjectVersions` supports `prefix`, `delimiter`,
`key-marker`, `version-id-marker`, and `max-keys` (up to 1000). MFA Delete,
lifecycle expiration of old versions, and `CopyObject` are not implemented; to
restore an older version, remove the newer versions or delete marker, or
download the old version and upload it again.

Object uploads and downloads stream through the filesystem rather than being
buffered entirely in memory. An upload's SHA-256 payload hash is checked while
the body is written; a mismatched body is not committed as an object.

### Web storage console

Open `http://localhost:9000/ui/` to manage buckets and objects in a browser.
Sign in with the configured S3 access key, secret key, and region. The console
lists, creates, and deletes buckets; lists objects; and uploads and downloads
one or more files at a time. It can delete individual or selected files, and
delete folders recursively after confirmation. Multiple downloads are started
as individual browser downloads. The console can also create and navigate
folders inside a bucket; folders are represented as S3 key prefixes and
zero-byte marker objects. Bucket deletion follows S3 behavior and succeeds
only when the bucket is empty, including any old versions and delete markers.

Each bucket shows its versioning status with buttons to enable or suspend
versioning. Once a bucket has versioning, **Show all versions** lists every
version and delete marker (with its version ID, a *Latest* badge, and a
*Delete marker* badge) so that individual versions can be downloaded or
permanently deleted, and delete markers removed to restore a file. While
versioning is on, ordinary **Delete** actions add delete markers and keep
earlier versions; the confirmation dialogs say so.

The console signs requests in the browser using SigV4 and calls the existing
S3 API; it adds no unauthenticated management API. The secret key is kept only
in page memory and is not sent to the server. Use localhost or HTTPS: Web
Crypto requires a secure browser context, and Tinio's HTTP listener does not
provide transport encryption.

### Request handling and authentication

1. The server verifies the SigV4 `Authorization` header and credential scope.
   The service name must be `s3`, and the region must match `S3_REGION`.
2. Requests must include `X-Amz-Date` and `X-Amz-Content-Sha256`. Timestamps
   more than 15 minutes from the server clock are rejected.
3. For a hexadecimal payload hash, the request body is checked as it streams.
   `UNSIGNED-PAYLOAD` is also accepted; in that mode the body itself is not
   integrity-checked.
4. Paths are routed to bucket, CORS, versioning, or object operations. Browser
   preflight `OPTIONS` requests are evaluated against CORS rules before
   authentication.
   Bucket names are validated before they are used in filesystem paths; object
   keys are not used as paths.
5. Storage results are returned as S3-style status codes and XML responses.

Only header-based SigV4 authentication is implemented. A single access key and
secret key are shared by the whole server; there is no user, IAM, or per-bucket
authorization model.

### Storage layout and behavior

`S3_DATA_DIR` contains a `buckets` directory, with separate object data,
metadata, optional CORS rules, and versioning state for each bucket:

```text
<data-dir>/
  buckets/
    <bucket>/
      objects/<hash-prefix>/<sha256-of-key>
      metadata/<hash-prefix>/<sha256-of-key>.json
      versions/<hash-prefix>/<sha256-of-key>/<version-id>.json
      versions/<hash-prefix>/<sha256-of-key>/<version-id>.data
      versioning.json
      cors.xml
```

The object key is stored in its JSON metadata. Hash-derived file names avoid
path traversal and filesystem component-length issues. Metadata records include
the key, size, MD5 ETag, content type, modification time, and, for versioned
objects, the version ID. ETags are MD5 digests for single-part uploads; they are
not a general content-integrity guarantee for other S3 upload modes.

The `objects/` and `metadata/` entries always hold the *current* version of a
key, exactly as in an unversioned bucket. When a version stops being current,
or a delete marker is created, its files move to `versions/` (delete markers
have a `.json` file only). `versioning.json` appears once versioning has been
configured. Deleting the current version moves the newest remaining version back
into `objects/` and `metadata/`.

Uploads are written to temporary files in the destination directory. After
the body is fully read and its payload hash passes, the data and metadata files
are renamed into place. A failure between those renames can leave data and
metadata out of sync; this design does not provide transactional storage or a
crash-recovery journal. Within the single server process, writes and deletes
to the same key are serialized with striped locks so concurrent versioned
writes cannot interleave.

The filesystem is the source of truth. Listing walks the metadata tree and
sorts matching keys in memory, so listing cost grows with object count; version
listings also walk the `versions/` tree. The service is intended for modest
deployments, not large-scale or multi-node storage.

### Listing behavior

Listings support `prefix`, `delimiter`, and `max-keys` (up to 1000). List V2
supports `start-after` and a continuation token. The token encodes the last key
or common prefix and is an implementation detail, not a durable cursor across
storage changes. Legacy `marker` is accepted. Delimiters group keys into common
prefixes. Object listings show only current versions; keys whose newest version
is a delete marker are omitted.

The listing response includes object size, modification time, quoted ETag, and
`STANDARD` storage class. `?versions` listings return `Version` and
`DeleteMarker` entries, newest version first for each key, with `IsLatest`.

### Limitations and future work

Multipart upload, ACLs, bucket policies, virtual-host-style
addressing, presigned URLs, range and conditional requests, and most of the S3
API are not implemented. Versioning does not implement MFA Delete or lifecycle
rules, and there is no `CopyObject`. TLS is not provided; use a reverse proxy for HTTPS,
and do not expose the plaintext listener directly to untrusted networks.

Broader compatibility would require protocol tests against intended clients,
and design work for multipart state, richer object metadata, per-bucket
authorization, crash-safe data/metadata commits, concurrent mutation
guarantees, and continuation tokens bound to listing parameters.

## Build and run on Linux

Install Git and Docker Engine, then clone the source:

```sh
git clone https://github.com/shinichiroseki/tinio.git
cd tinio
```

From inside an existing checkout, update it before rebuilding:

```sh
git pull --ff-only
```

Build the image from the checkout directory. The multi-stage build compiles a
static Linux binary and packages it in the BusyBox runtime image; a Go
installation on the host is not required.

```sh
docker build -t tinio:latest .
```

To compile the Linux executable directly on a Linux host instead of building
the image:

```sh
CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o tinio .
```

### Create persistent storage and start the container

Create a named Docker volume once. Docker keeps this volume when the container
is stopped, removed, or recreated:

```sh
docker volume create tinio-data
docker volume inspect tinio-data
```

Set deployment credentials in the shell, then start the server with the named
volume mounted at `/data`. Replace the placeholders; do not use them as
production credentials.

```sh
export S3_ACCESS_KEY='replace-with-access-key'
export S3_SECRET_KEY='replace-with-secret-key'

docker run -d \
  --name tinio \
  --restart unless-stopped \
  -p 9000:9000 \
  -e S3_ACCESS_KEY \
  -e S3_SECRET_KEY \
  -e S3_REGION=us-east-1 \
  -v tinio-data:/data \
  tinio:latest
```

The server listens on port `9000`. An AWS SDK/client should use
`http://localhost:9000`, path-style addressing, the configured credentials, and
the configured region.

### Create a bucket with curl

Use curl 7.75.0 or later, which supports AWS Signature Version 4 with
`--aws-sigv4`. Set credentials and the same region configured on the server,
then send a signed, empty-body `PUT` request to the bucket URL:

```sh
export S3_ACCESS_KEY='replace-with-access-key'
export S3_SECRET_KEY='replace-with-secret-key'
export S3_REGION='us-east-1'

curl --include \
  --aws-sigv4 "aws:amz:${S3_REGION}:s3" \
  --user "${S3_ACCESS_KEY}:${S3_SECRET_KEY}" \
  --request PUT \
  http://localhost:9000/example-bucket
```

An HTTP `200 OK` response means the bucket was created. The example bucket
name must follow S3 bucket naming rules. If the bucket already exists, the
server responds with `BucketAlreadyOwnedByYou`. Older curl releases such as
7.76 may omit `x-amz-content-sha256` for an empty request body; Tinio accepts
that legacy form only when the request has no body. Curl 7.76.1 also omits a
non-default port from the signed `host` value; Tinio accepts that form as well
as the port-qualified host used by other clients.

### Upload with AWS CLI

AWS CLI v2 can upload objects using its CRT transfer client and the
`STREAMING-UNSIGNED-PAYLOAD-TRAILER` format. Tinio decodes the `aws-chunked`
stream and validates its CRC64/NVME checksum trailer.

```sh
aws s3 cp ./main.go s3://example-bucket/ \
  --endpoint-url http://localhost:9000 \
  --region us-east-1
```

To stop and remove the container without deleting stored objects:

```sh
docker stop tinio
docker rm tinio
```

The `tinio-data` volume remains and can be mounted into a replacement
container. **Removing the volume deletes its data**:

```sh
docker volume rm tinio-data
```

### Windows PowerShell

Clone the repository in PowerShell:

```powershell
git clone https://github.com/shinichiroseki/tinio.git
Set-Location tinio
```

From inside an existing checkout, update before rebuilding:

```powershell
git pull --ff-only
```

Build and run the same Docker image:

```powershell
docker build -t tinio:latest .
docker volume create tinio-data
docker run -d --name tinio -p 9000:9000 `
  -e S3_ACCESS_KEY=my-access-key `
  -e S3_SECRET_KEY=my-secret-key `
  -e S3_REGION=us-east-1 `
  -v tinio-data:/data `
  tinio:latest
```

Use real secrets supplied through your deployment's secret-management
mechanism, rather than committing them to source control.

## Configuration

| Variable | Default | Description |
| --- | --- | --- |
| `S3_ADDR` | `:9000` | HTTP listen address |
| `S3_DATA_DIR` | `/data` | Storage root |
| `S3_REGION` | `us-east-1` | SigV4 credential-scope region |
| `S3_ACCESS_KEY` | required | SigV4 access key |
| `S3_SECRET_KEY` | required | SigV4 secret key |
