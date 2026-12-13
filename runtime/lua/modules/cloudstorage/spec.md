<!-- SPDX-License-Identifier: MPL-2.0 -->

# cloudstorage

Cloud storage operations for S3, GCS, and other providers. Storage, network, IO.

## Loading

```lua
local cloudstorage = require("cloudstorage")
```

## Functions

### get(id: string) → Storage, error

Acquires a cloud storage resource by ID.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| id | string | yes | - | Resource ID (format: "namespace:name") |

**Returns:**
- Success: `Storage` - storage connection object
- Error: `nil, error` - error is structured (has `:kind()`, `:message()`)

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| id is empty string | errors.INVALID | no |
| resource not found | errors.NOT_FOUND | no |
| resource is not cloud storage | errors.INVALID | no |
| resource store/registry not found | errors.INTERNAL | no |
| permission denied | errors.PERMISSION_DENIED | no |

**Notes:**
- Resource is automatically released when script completes
- Call `storage:release()` to release early
- Security policy enforced via `cloudstorage.get` permission

## Types

### Storage

Returned by `cloudstorage.get()`. Provides methods for cloud storage operations.

| Method | Signature | Returns | Notes |
|--------|-----------|---------|-------|
| list_objects | (options?: table) | table, error | Lists objects with optional filtering |
| head_object | (key: string) | table, error | Fetches full metadata for a single object |
| download_object | (key: string, writer: io.Writer, options?: table) | boolean, error | Downloads object to writer |
| upload_object | (key: string, content: string \| io.Reader, options?: table) | boolean, error | Uploads object from string or reader |
| copy_object | (src_key: string, dst_key: string, options?: table) | table, error | Copies an object server-side |
| delete_objects | (keys: string[]) | boolean, error | Deletes multiple objects |
| presigned_get_url | (key: string, options?: table) | string, error | Generates presigned download URL |
| presigned_put_url | (key: string, options?: table) | string, error | Generates presigned upload URL |
| create_multipart_upload | (key: string, options?: table) | table, error | Starts a presigned multipart upload |
| presigned_part_urls | (key: string, upload_id: string, options: table) | table, error | Generates presigned URLs for upload parts |
| complete_multipart_upload | (key: string, upload_id: string, parts: table) | table, error | Assembles the object from uploaded parts |
| abort_multipart_upload | (key: string, upload_id: string) | boolean, error | Discards an in-progress multipart upload |
| open_reader | (key: string, options?: table) | Reader, error | Opens a ranged random-access reader over an object |
| release | () | boolean | Releases storage resource |

#### storage:list_objects(options?: table) → table, error

Lists objects in storage with optional filtering.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| options | table | no | nil | Filtering and pagination options |

**options fields:**

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| prefix | string | "" | Filter objects starting with prefix |
| max_keys | integer | 0 | Maximum objects to return (0 = unlimited) |
| continuation_token | string | "" | Pass the previous page’s `next_continuation_token` unchanged. |
| include_owner | boolean | false | When true, populate `owner` on each result (S3: FetchOwner=true) |
| include_versions | boolean | false | List object versions with S3 `ListObjectVersions`. Keep the same `include_versions` setting across pages. Buckets that have never enabled versioning return the current null version for each key. |

**Returns:**
- Success: `table` - result table with fields below
- Error: `nil, error` - error is structured

**Result table:**

| Field | Type | Notes |
|-------|------|-------|
| objects | table[] | Array of object metadata tables |
| is_truncated | boolean | True if more results available |
| next_continuation_token | string | Opaque token for the next page. Empty when the listing is complete. |

A version-list page can end between two versions of the same key. The token carries the S3 key and version markers needed to resume there. Updated runtimes also accept raw key markers saved by older runtimes. Once a listing receives a new version token, route its remaining pages to an updated runtime. After a rollback, restart that listing from the first page.

**Object metadata table:**

| Field | Type | Notes |
|-------|------|-------|
| key | string | Object key/path |
| size | integer | Object size in bytes |
| content_type | string | MIME type (empty for ListObjectsV2 — use `head_object` to retrieve) |
| etag | string | Entity tag |
| storage_class | string | Storage class (e.g. STANDARD, STANDARD_IA, GLACIER) |
| last_modified | integer | Last-modified timestamp in Unix seconds (omitted if zero) |
| version_id | string | Object version ID (only present when `include_versions = true`) |
| owner | table | `{ id = string, display_name = string }` — only present when `include_owner = true` |

**Errors (structured):**

| Condition | Kind |
|-----------|------|
| storage released | errors.INVALID |
| provider failure | see [Provider errors](#provider-errors) |

**Yields:** until operation completes

```lua
local result, err = storage:list_objects({ prefix = "photos/", max_keys = 100 })
if err then error(err) end

for _, obj in ipairs(result.objects) do
    print(obj.key, obj.size, obj.content_type)
end

if result.is_truncated then
    local next_result = storage:list_objects({
        prefix = "photos/",
        continuation_token = result.next_continuation_token
    })
end
```

#### storage:head_object(key: string) → table, error

Fetches full metadata for a single object, including user-defined metadata (`x-amz-meta-*`).
Useful when you need richer information than `list_objects` provides — list responses do not
include user metadata, and `content_type` is only populated by `head_object` (or after the
provider has set it on upload).

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key |

**Returns:**
- Success: `table` — see fields below
- Error: `nil, error` — structured error

**Result table:**

| Field | Type | Notes |
|-------|------|-------|
| size | integer | Object size in bytes |
| etag | string | Entity tag (RFC 7232 form, including the surrounding `"` quotes) — pass it back as-is to `if_match` / `if_none_match` |
| content_type | string | MIME type |
| cache_control | string | Cache-Control header |
| content_disposition | string | Content-Disposition header |
| content_encoding | string | Content-Encoding header |
| storage_class | string | Storage class |
| version_id | string | Version ID (omitted when empty) |
| last_modified | integer | Last-modified timestamp in Unix seconds (sub-second precision is dropped; omitted if zero) |
| metadata | table<string,string> | User-defined metadata. AWS lowercases keys. Always present — empty table when there is no user metadata. |
| headers | table<string,string> | Raw HTTP response headers (lowercased keys; multi-valued joined with `, `). Escape hatch for provider-specific fields not modeled above (e.g. `x-amz-tagging-count`, `x-amz-replication-status`, `x-amz-server-side-encryption`). Always present — empty when the provider sends no headers. |

**Errors (structured):**

| Condition | Kind |
|-----------|------|
| key empty | errors.INVALID |
| storage released | errors.INVALID |
| object not found | errors.NOT_FOUND |
| provider failure | see [Provider errors](#provider-errors) |

```lua
local head, err = storage:head_object("uploads/photo.jpg")
if err then error(err) end
print(head.content_type, head.size, head.metadata.uploaded_by)
```

#### storage:download_object(key: string, writer: io.Writer, options?: table) → boolean, error

Downloads an object to an io.Writer (typically fs.File).

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key to download |
| writer | io.Writer | yes | - | Destination writer (e.g., fs.File) |
| options | table | no | nil | Download options |

**options fields:**

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| range | string | "" | Byte range (e.g., "bytes=0-1023" for first 1KB) |
| if_match | string | "" | Only download if the object's current ETag matches |
| if_none_match | string | "" | Only download if the object's current ETag does NOT match |

**Returns:**
- Success: `true`
- Error: `nil, error` - error is structured

**Errors (structured):**

| Condition | Kind |
|-----------|------|
| key empty | errors.INVALID |
| storage released | errors.INVALID |
| writer not io.Writer | errors.INVALID |
| object not found | errors.NOT_FOUND |
| if_match / if_none_match precondition fails | errors.CONFLICT (message `precondition_failed`) |
| provider failure | see [Provider errors](#provider-errors) |

**Yields:** until download completes

**Notes:**
- Writer must implement io.Writer interface (e.g., fs.File opened with "w" or "a" mode)
- Content is written to writer as it's downloaded

```lua
local fs = require("fs")
local vol, _ = fs.get("app:temp")
local file, _ = vol:open("/downloaded.txt", "w")
local ok, err = storage:download_object("data/file.txt", file)
file:close()
if err then error(err) end
```

#### storage:upload_object(key: string, content: string | io.Reader, options?: table) → boolean, error

Uploads an object from string or io.Reader. The optional fourth argument carries
metadata and HTTP headers that are sent to the provider, plus optional ETag-based
preconditions.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key/path |
| content | string \| io.Reader | yes | - | Content as string or reader (e.g., fs.File) |
| options | table | no | nil | Metadata, headers, and preconditions |

**options fields:**

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| content_type | string | "" | Content-Type header |
| cache_control | string | "" | Cache-Control header |
| content_disposition | string | "" | Content-Disposition header |
| content_encoding | string | "" | Content-Encoding header |
| metadata | table<string,string> | nil | User metadata; AWS lowercases keys |
| if_match | string | "" | Only upload if the existing object's ETag matches |
| if_none_match | string | "" | Only upload if no object exists ("*") or its ETag does not match |
| only_if_absent | boolean | false | Friendly alias for `if_none_match = "*"`. When `true`, overrides any explicit `if_none_match`. |
| headers | table<string,string> | nil | Raw HTTP request headers passed verbatim to the provider. Escape hatch for provider-specific options (e.g. `x-amz-tagging`, `x-amz-server-side-encryption`, `x-amz-website-redirect-location`). Headers participate in request signing. |

**Returns:**
- Success: `true`
- Error: `nil, error` - error is structured

**Errors (structured):**

| Condition | Kind |
|-----------|------|
| key empty | errors.INVALID |
| content nil | errors.INVALID |
| storage released | errors.INVALID |
| if_match / if_none_match precondition fails | errors.CONFLICT (message `precondition_failed`) |
| provider failure | see [Provider errors](#provider-errors) |

**Yields:** until upload completes

**Notes:**
- String content is converted to bytes automatically
- io.Reader content (e.g., fs.File) should be opened in read mode ("r")
- stream.Stream content (request bodies, multipart files, archive entries)
  is consumed as a stream — the object is never buffered whole in memory
- File is read completely during upload

```lua
-- Upload string
storage:upload_object("data/hello.txt", "Hello, World!")

-- Upload with metadata and Content-Type
storage:upload_object("data/photo.jpg", bytes, {
    content_type = "image/jpeg",
    cache_control = "max-age=86400",
    metadata = { uploaded_by = "tests", env = "staging" },
})

-- Optimistic concurrency: only upload if no object exists yet.
-- The two forms are equivalent; only_if_absent is the Lua-friendly alias.
local _, err = storage:upload_object("data/once.txt", "first", { if_none_match = "*" })
local _, err = storage:upload_object("data/once.txt", "first", { only_if_absent = true })
if err and err:kind() == errors.CONFLICT then
    -- another writer beat us to it
end
```

#### storage:copy_object(src_key: string, dst_key: string, options?: table) → table, error

Copies an object inside the storage without moving its data through the caller.
The destination is replaced when it exists.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| src_key | string | yes | - | Source object key |
| dst_key | string | yes | - | Destination object key |
| options | table | no | nil | Metadata directive and preconditions |

**options fields:**

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| metadata_directive | string | "COPY" | `"COPY"` keeps the source content type and user metadata; `"REPLACE"` stores the `metadata` and `content_type` given here instead |
| metadata | table<string,string> | nil | Destination user metadata. Requires `"REPLACE"` |
| content_type | string | "" | Destination Content-Type. Requires `"REPLACE"`; with `"REPLACE"` and no `content_type` the provider default applies |
| if_match | string | "" | Source condition: copy only if the source object's ETag matches |
| if_none_match | string | "" | Destination condition: `"*"` copies only if the destination does not exist (where the provider supports it) |

**Returns:**
- Success: `{ etag: string, last_modified?: number }` of the destination (`last_modified` is Unix seconds)
- Error: `nil, error` - error is structured

**Errors (structured):**

| Condition | Kind |
|-----------|------|
| src_key or dst_key empty | errors.INVALID |
| metadata_directive not `"COPY"` or `"REPLACE"` | errors.INVALID |
| `metadata` or `content_type` without `"REPLACE"` | errors.INVALID |
| src_key equals dst_key without `"REPLACE"` | errors.INVALID |
| storage released | errors.INVALID |
| source does not exist | errors.NOT_FOUND (message `not_found`) |
| if_match / if_none_match precondition fails | errors.CONFLICT (message `precondition_failed`) |
| provider does not support server-side copy | errors.UNAVAILABLE (not retryable) |
| provider failure | see [Provider errors](#provider-errors) |

**Yields:** until the copy completes

**Notes:**
- Copying onto the same key with `metadata_directive = "REPLACE"` rewrites the
  object in place and refreshes its `last_modified`. Pass the existing
  `content_type` (read with `head_object`) to keep it.
- Sources above 5 GiB are copied part by part (S3 `UploadPartCopy`, 1 GiB
  ranges, pinned to the source ETag) and assembled into the destination, so
  there is no size limit beyond the provider's. The resulting ETag is the
  multipart ETag, not the source's. A failed multipart copy leaves no
  destination and no orphaned upload.
- Cache-Control, Content-Disposition and Content-Encoding follow the directive
  with the content type: kept with `"COPY"`, dropped with `"REPLACE"`.

```lua
-- Duplicate an object with its metadata
local res, err = storage:copy_object("models/a.bin", "models/b.bin")

-- Refresh last_modified on immutable content
local head = storage:head_object("models/a.bin")
storage:copy_object("models/a.bin", "models/a.bin", {
    metadata_directive = "REPLACE",
    content_type = head.content_type,
    metadata = head.metadata,
})

-- Copy only if the source has not changed and the destination is free
local _, err = storage:copy_object("in/x", "out/x", { if_match = etag, if_none_match = "*" })
if err and err:kind() == errors.CONFLICT then
    -- source changed or destination exists
end
```

#### storage:delete_objects(keys: string[]) → boolean, error

Deletes multiple objects.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| keys | string[] | yes | - | Array of object keys to delete |

**Returns:**
- Success: `true`
- Error: `nil, error` - error is structured

**Errors (structured):**

| Condition | Kind |
|-----------|------|
| storage released | errors.INVALID |
| provider failure | see [Provider errors](#provider-errors) |

**Yields:** until deletion completes

**Notes:**
- Deleting non-existent objects does not cause error
- All deletions are attempted even if some fail

```lua
storage:delete_objects({"file1.txt", "file2.txt", "dir/file3.txt"})
```

#### storage:presigned_get_url(key: string, options?: table) → string, error

Generates a presigned URL for downloading an object without credentials.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key |
| options | table | no | nil | URL options |

**options fields:**

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| expiration | integer | 3600 | Seconds until URL expires (default 1 hour) |

**Returns:**
- Success: `string` - presigned URL
- Error: `nil, error` - error is structured

**Errors (structured):**

| Condition | Kind |
|-----------|------|
| key empty | errors.INVALID |
| storage released | errors.INVALID |
| provider failure | see [Provider errors](#provider-errors) |

**Yields:** until URL generation completes

**Notes:**
- URL is valid for specified expiration time
- Anyone with URL can download the object during expiration window
- Expiration is in seconds

```lua
local url, err = storage:presigned_get_url("data/file.txt", { expiration = 7200 })
if err then error(err) end
print("Download URL:", url)
```

#### storage:presigned_put_url(key: string, options?: table) → string, error

Generates a presigned URL for uploading an object without credentials.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key |
| options | table | no | nil | URL options |

**options fields:**

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| expiration | integer | 3600 | Seconds until URL expires (default 1 hour) |
| content_type | string | "" | Expected content type |
| content_length | integer | 0 | Expected content length in bytes |

**Returns:**
- Success: `string` - presigned URL
- Error: `nil, error` - error is structured

**Errors (structured):**

| Condition | Kind |
|-----------|------|
| key empty | errors.INVALID |
| storage released | errors.INVALID |
| provider failure | see [Provider errors](#provider-errors) |

**Yields:** until URL generation completes

**Notes:**
- URL is valid for specified expiration time
- Anyone with URL can upload to the object during expiration window
- content_type and content_length constraints may be enforced by provider

```lua
local url, err = storage:presigned_put_url("data/upload.txt", {
    expiration = 3600,
    content_type = "text/plain",
    content_length = 1024
})
if err then error(err) end
print("Upload URL:", url)
```

#### storage:create_multipart_upload(key: string, options?: table) → table, error

Starts a presigned multipart upload for objects too large for a single
presigned PUT (S3 caps one PUT at 5 GiB; multipart objects go up to 5 TB).
The provider must support the multipart capability; otherwise the call fails
with `errors.UNAVAILABLE`.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key/path of the final object |
| options | table | no | nil | Object attributes, see below |

**options fields:** `content_type`, `cache_control`, `content_disposition`,
`content_encoding`, `metadata` (table<string,string>), `headers`
(table<string,string>, raw pass-through) — same semantics as
`upload_object`. Multipart creation returns `errors.INVALID` before
dispatch when the caller requests a nonempty `if_match` or `if_none_match`,
or sets `only_if_absent` to true. Empty ETags and `only_if_absent = false`
allow an unconditional upload.

**Returns:**
- Success: `table` with `upload_id` (string) — identifies the upload for all
  subsequent part/complete/abort calls
- Error: `nil, error`

**Notes:**
- An upload that is never completed keeps its parts stored (and billed)
  until aborted. Always `abort_multipart_upload` on failure, and configure a
  bucket lifecycle rule (`AbortIncompleteMultipartUpload`) as a backstop.

```lua
local mp, err = storage:create_multipart_upload("backups/huge.zip", {
    content_type = "application/zip",
    metadata = { source = "uploader" },
})
if err then error(err) end
print("upload id:", mp.upload_id)
```

#### storage:presigned_part_urls(key: string, upload_id: string, options: table) → table, error

Generates presigned PUT URLs for parts of an in-progress multipart upload.
Each URL is uploaded to with a plain HTTP PUT (typically by a browser); the
response's `ETag` header must be collected for `complete_multipart_upload`.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key |
| upload_id | string | yes | - | From create_multipart_upload |
| options | table | yes | - | Part selection, see below |

**options fields:**

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| parts | number[] | - | Explicit part numbers to presign (1-based, ≤ 10000) |
| count | number | - | Convenience: presign parts 1..count |
| headers | table<string,string> | nil | Headers required on each part request (for example SSE-C headers); they are included in the signature and must also be sent by the uploader |
| expiration | number | 3600 | Seconds until the URLs expire |

Exactly one of `parts` or `count` is required. At most 1000 URLs per call —
presign in pages for very large objects.

**Returns:**
- Success: array of `{ part_number = number, url = string }`
- Error: `nil, error`

**Notes:**
- Every part except the last must be at least 5 MiB (S3 protocol rule,
  enforced at complete time). 10000 parts × part size bounds the object
  size; 64 MiB parts cover objects up to 640 GiB.

```lua
local urls, err = storage:presigned_part_urls(key, mp.upload_id, {
    count = 3, expiration = 900,
})
-- urls[1].part_number == 1, urls[1].url == "https://..."
```

#### storage:complete_multipart_upload(key: string, upload_id: string, parts: table) → table, error

Assembles the final object from uploaded parts. Parts may be reported in any
order; they are sorted by part number before completion.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key |
| upload_id | string | yes | - | From create_multipart_upload |
| parts | table | yes | - | Array of `{ part_number = number, etag = string }` |

**Returns:**
- Success: `table` with `etag` (string), plus `version_id` and `location`
  when the provider reports them
- Error: `nil, error` — unknown upload IDs map to `errors.NOT_FOUND`

```lua
local done, err = storage:complete_multipart_upload(key, mp.upload_id, {
    { part_number = 1, etag = etag1 },
    { part_number = 2, etag = etag2 },
})
```

#### storage:abort_multipart_upload(key: string, upload_id: string) → boolean, error

Discards an in-progress multipart upload and frees its stored parts.
Aborting an unknown/already-completed upload maps to `errors.NOT_FOUND` on
most providers.

```lua
local ok, err = storage:abort_multipart_upload(key, mp.upload_id)
```

#### storage:open_reader(key: string, options?: table) → Reader, error

Opens a random-access reader over an object using ranged GETs — no local
staging, no full download. The primary consumer is `archive.open(reader)`,
which reads multi-GB zips straight out of object storage with bounded
memory.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string | yes | - | Object key |
| options | table | no | nil | Block tuning, see below |

**options fields:**

| Field | Type | Default | Notes |
|-------|------|---------|-------|
| block_size | number | 8388608 | Ranged-GET unit in bytes (64 KiB – 128 MiB) |
| cache_blocks | number | 4 | Resident LRU blocks (1 – 64). `block_size × cache_blocks` may not exceed 256 MiB |

**Returns:**
- Success: `Reader` (see type below)
- Error: `nil, error` — missing objects map to `errors.NOT_FOUND`

**Notes:**
- The object's ETag is pinned at open time and sent as `If-Match` on every
  ranged read: if the object is overwritten mid-read, reads fail with
  `errors.CONFLICT` instead of silently mixing two object generations.
  (Providers that ignore preconditions lose this protection — see
  portability notes.)
- Cache-miss reads perform blocking network IO in the calling task and
  serialize concurrent readers; sequential per-entry access (the archive
  pattern) is the intended shape.
- The reader is closed automatically at task end if not closed explicitly.

```lua
local reader, err = storage:open_reader("uploads/huge.zip", {
    block_size = 8 * 1024 * 1024,
})
if err then error(err) end

local r = assert(archive.open(reader))     -- random access over S3
for e in r:entries() do print(e.name, e.size) end
r:close()
reader:close()
```

### Reader

Returned by `storage:open_reader()`. A random-access handle other modules
can consume as a seekable source (`archive.open`).

| Method | Signature | Returns | Notes |
|--------|-----------|---------|-------|
| size | () | number | Object size in bytes (from open-time stat) |
| key | () | string | Object key the reader reads from |
| close | () | boolean, error | Releases the block cache; idempotent |

#### storage:release() → boolean

Releases the storage resource.

**Returns:** `true` (always)

**Notes:**
- Idempotent - safe to call multiple times
- All subsequent operations will fail with "storage has been released" error
- Resource is automatically released when script completes

```lua
storage:release()
```

## Dependencies

### io.Writer and io.Reader

Used by `download_object` (writer) and `upload_object` (reader/content).

The fs.File type implements both io.Writer and io.Reader:
- io.Writer: file opened with "w" or "a" mode
- io.Reader: file opened with "r" mode

See fs module spec for File type details.

## Errors

This module returns structured errors. Check kind with `errors.*` constants:

```lua
local storage, err = cloudstorage.get("app:storage")
if err then
    if err:kind() == errors.NOT_FOUND then
        -- resource doesn't exist
    elseif err:kind() == errors.INVALID then
        -- bad input or storage released
    end
    error(err:message())
end
```

**Possible kinds:** `errors.INVALID`, `errors.NOT_FOUND`, `errors.CONFLICT`,
`errors.PERMISSION_DENIED`, `errors.UNAVAILABLE`, `errors.RATE_LIMITED`,
`errors.TIMEOUT`, `errors.CANCELED`, `errors.INTERNAL`

### Provider errors

Every storage method that reaches the provider classifies its failures the
same way, so a caller can tell a missing bucket from rejected credentials or
an unreachable endpoint without reading the message.

| Condition | Kind | Retryable |
|-----------|------|-----------|
| missing key, bucket, upload or version | errors.NOT_FOUND (message `not_found`) | no |
| if_match / if_none_match precondition fails | errors.CONFLICT (message `precondition_failed`) | no |
| credentials rejected, expired or lacking permission | errors.PERMISSION_DENIED | no |
| conflicting concurrent operation | errors.CONFLICT | no |
| request rejected as malformed | errors.INVALID | no |
| provider throttles the request | errors.RATE_LIMITED | yes |
| provider server error or endpoint unreachable | errors.UNAVAILABLE | yes |
| provider or transport timeout | errors.TIMEOUT | yes |
| caller deadline expired | errors.TIMEOUT | no |
| caller canceled | errors.CANCELED | no |
| anything else | errors.INTERNAL | no |

Retryability follows the AWS SDK retry policy where it has a verdict (for
example a DNS name that does not exist is `errors.UNAVAILABLE` but not
retryable). Provider-reported failures carry `err:details()` with `code`
(provider error code, e.g. `NoSuchBucket`, `InvalidAccessKeyId`),
`status_code`, `request_id`, `operation` and `bucket` when known.
`delete_objects` failures reported per key carry `failed` (key count) and
take the kind shared by every key, or `errors.INTERNAL` when keys fail for
different reasons.

```lua
local result, err = storage:list_objects()
if err then
    if err:kind() == errors.NOT_FOUND then
        -- err:details().code == "NoSuchBucket"
    elseif err:kind() == errors.PERMISSION_DENIED then
        -- credentials rejected
    elseif err:retryable() then
        -- transient: unavailable, throttled or timed out
    end
end
```

## Example

```lua
local cloudstorage = require("cloudstorage")
local fs = require("fs")

-- Get storage connection
local storage, err = cloudstorage.get("app.production:s3-bucket")
if err then error(err) end

-- Upload a file
local ok, err = storage:upload_object("backups/data.txt", "Backup data content")
if err then error(err) end

-- List objects
local result, err = storage:list_objects({ prefix = "backups/", max_keys = 10 })
if err then error(err) end

for _, obj in ipairs(result.objects) do
    print(string.format("%s - %d bytes", obj.key, obj.size))
end

-- Download to file
local vol, _ = fs.get("app:temp")
local file, _ = vol:open("/downloaded.txt", "w")
local ok, err = storage:download_object("backups/data.txt", file)
file:close()
if err then error(err) end

-- Generate presigned URL
local url, err = storage:presigned_get_url("backups/data.txt", { expiration = 3600 })
if err then error(err) end
print("Share this URL:", url)

-- Cleanup
storage:delete_objects({"backups/data.txt"})
storage:release()
```

## Portability notes

The S3 protocol is implemented by many backends (AWS, MinIO, Cloudflare R2,
Backblaze B2, DigitalOcean Spaces, Wasabi, Scaleway, OVH, IBM, Oracle,
Alibaba OSS, Tencent COS, Ceph RGW, etc.) with subtle behavior differences.
The most important caveats:

- **`etag` is not a content checksum.** AWS multipart uploads return
  `<md5>-<partCount>`. SSE-KMS / SSE-C objects return opaque values.
  Backblaze B2 returns SHA-1 shaped like an MD5 string. Use `etag` only for
  round-tripping into `if_match` / `if_none_match` against the same backend.
- **Conditional ops are not universally honored.** AWS, MinIO and R2 respect
  `if_match` / `if_none_match` correctly; some older or self-hosted
  S3-compatible implementations silently ignore them, so `only_if_absent`
  may degrade into "always overwrite." Validate against your backend if
  optimistic concurrency is critical.
- **`version_id`.** Cloudflare R2 (as of writing) and several other
  S3-compatible backends do not implement versioning at all;
  `include_versions = true` returns an empty result or an error there.
  The literal string `"null"` is a valid version_id for objects created
  before versioning was enabled. Don't parse version_id values.
- **`storage_class` values are provider-specific.** Most single-tier
  backends (R2, B2, DO Spaces, Wasabi, MinIO) report `STANDARD` always.
  AWS, Scaleway, IBM, Alibaba and Tencent expose richer tiers with
  different vocabularies. Ceph operators can configure arbitrary
  placement-target names. Code that branches on `storage_class` is
  implicitly coupled to a specific deployment.
- **`metadata`.** Limits vary (AWS ~2 KB total, R2 8 KB, MinIO ~32 KB).
  Stick to ASCII values and stay under 2 KB to be portable. Keys come back
  lowercased on every reasonable provider.
- **`headers` escape-hatch.** Use this when you need a provider-specific
  feature (tagging, SSE, replication) that is not modeled as a typed
  field. The trade-off is that you are now coupled to that backend's
  header conventions.

## Changelog

### Server-side copy

- `storage:copy_object(src_key, dst_key, options)` copies an object inside the
  storage; see the method reference for directives, preconditions and errors.

### Classified provider errors

- Every provider-reaching method returns errors with a kind, a retryable flag
  and provider details (see [Provider errors](#provider-errors)); failures that
  previously arrived without a kind now report `errors.PERMISSION_DENIED`,
  `errors.UNAVAILABLE`, `errors.RATE_LIMITED`, `errors.TIMEOUT`,
  `errors.CANCELED`, `errors.INVALID` or `errors.INTERNAL`.
- `list_objects` on a missing bucket returns `errors.NOT_FOUND` (message
  `not_found`, `details.code == "NoSuchBucket"`).
- `not_found` and `precondition_failed` errors carry the provider details.

### Presigned multipart uploads + ranged random-access reader

All additions are purely additive; pre-existing call signatures keep working unchanged.

**New methods — presigned multipart uploads** (provider capability; S3 implements it, others fail with `errors.UNAVAILABLE`):
- `storage:create_multipart_upload(key, options?)` → `{ upload_id }` — start a multipart upload for objects beyond the 5 GiB single-PUT limit.
- `storage:presigned_part_urls(key, upload_id, options)` → `[{ part_number, url }]` — presign part PUT URLs in batches (≤ 1000 per call), via `parts` array or `count` sugar.
- `storage:complete_multipart_upload(key, upload_id, parts)` → `{ etag, version_id?, location? }` — parts accepted in any order.
- `storage:abort_multipart_upload(key, upload_id)` → `boolean`.

**New method — ranged reader**:
- `storage:open_reader(key, options?)` → `Reader` — random access over an object through ranged GETs with an LRU block cache (`block_size`, `cache_blocks`); pins the open-time ETag via `If-Match` so concurrent overwrites surface as `errors.CONFLICT`. Consumable by `archive.open` for reading large archives directly from object storage.
- `open_reader` fails with `errors.UNAVAILABLE` when the provider cannot supply an ETag; it never serves an unpinned mixture of object versions.

**New type**
- `Reader` — `size()`, `key()`, `close()`; auto-closed at task end.

**New error kinds surfaced**
- `errors.UNAVAILABLE` — multipart operation on a provider without the capability.
- `errors.CONFLICT` (message `precondition_failed`) — ranged read after the object was overwritten.

### [#264](https://github.com/wippyai/runtime/pull/264) — object metadata, ETag, conditional ops, headers escape-hatch

All additions are purely additive; pre-existing call signatures keep working unchanged.

**New method**
- `storage:head_object(key)` → `result, error` — full per-object metadata, the only way to read user metadata (`x-amz-meta-*`).

**`storage:list_objects(options)` new options**
- `include_owner: boolean` — populates `owner` on each result (S3: `FetchOwner=true`).
- `include_versions: boolean` — switches to `ListObjectVersions`, fills `version_id`.

**`storage:list_objects` result — new fields per object**
- `last_modified` (Unix seconds)
- `storage_class` (string, provider-specific)
- `version_id` (only with `include_versions`)
- `owner` (table `{ id, display_name }`, only with `include_owner`)

**`storage:upload_object(key, content, options)` — new optional 4th arg**
- `content_type`, `cache_control`, `content_disposition`, `content_encoding`
- `metadata: table<string,string>` — user metadata (`x-amz-meta-*`)
- `if_match: string`, `if_none_match: string` — conditional upload
- `only_if_absent: boolean` — Lua-friendly alias for `if_none_match = "*"`
- `headers: table<string,string>` — raw HTTP request headers escape-hatch

**`storage:download_object(key, writer, options)` — new option fields**
- `if_match: string`, `if_none_match: string`

**`storage:head_object` result fields**
- `size`, `etag`, `content_type`, `cache_control`, `content_disposition`, `content_encoding`, `storage_class`, `version_id`, `last_modified`
- `metadata: table<string,string>` (always present)
- `headers: table<string,string>` (always present; lowercased keys)

**New error kinds surfaced**
- `errors.NOT_FOUND` — `head_object` / `download_object` on a missing key.
- `errors.CONFLICT` (message `"precondition_failed"`) — when `if_match` / `if_none_match` / `only_if_absent` fails.
