// SPDX-License-Identifier: MPL-2.0

package cloudstorage

import (
	"io"
	"math"
	"time"

	lua "github.com/wippyai/go-lua"
	csapi "github.com/wippyai/runtime/api/cloudstorage"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/resource"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	rtresource "github.com/wippyai/runtime/api/runtime/resource"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	"github.com/wippyai/runtime/runtime/security"
)

const storageTypeName = "cloudstorage.Storage"

var Module = &luaapi.ModuleDef{
	Name:        "cloudstorage",
	Description: "Cloud storage operations (S3, GCS, etc.)",
	Class:       []string{luaapi.ClassStorage, luaapi.ClassNetwork, luaapi.ClassIO},
	Build: func() (*lua.LTable, []luaapi.YieldType) {
		mod := &lua.LTable{}
		mod.RawSetString("get", lua.LGoFunc(apiGet))
		mod.Immutable = true

		value.RegisterTypeMethods(nil, storageTypeName, storageMetamethods, storageMethods)
		value.RegisterTypeMethods(nil, readerTypeName, readerMetamethods, readerMethods)

		return mod, []luaapi.YieldType{
			{Sample: &ListObjectsYield{}, CmdID: csapi.ListObjects},
			{Sample: &DownloadObjectYield{}, CmdID: csapi.DownloadObject},
			{Sample: &UploadObjectYield{}, CmdID: csapi.UploadObject},
			{Sample: &DeleteObjectsYield{}, CmdID: csapi.DeleteObjects},
			{Sample: &PresignedGetURLYield{}, CmdID: csapi.PresignedGetURL},
			{Sample: &PresignedPutURLYield{}, CmdID: csapi.PresignedPutURL},
			{Sample: &HeadObjectYield{}, CmdID: csapi.HeadObject},
			{Sample: &CreateMultipartUploadYield{}, CmdID: csapi.CreateMultipartUpload},
			{Sample: &PresignedPartURLsYield{}, CmdID: csapi.PresignedUploadPartURLs},
			{Sample: &CompleteMultipartUploadYield{}, CmdID: csapi.CompleteMultipartUpload},
			{Sample: &AbortMultipartUploadYield{}, CmdID: csapi.AbortMultipartUpload},
			{Sample: &OpenReaderYield{}, CmdID: csapi.OpenReader},
			{Sample: &CopyObjectYield{}, CmdID: csapi.CopyObject},
		}
	},
	Types: ModuleTypes,
}

// storageWrapper wraps a cloud storage instance with resource tracking.
type storageWrapper struct {
	storage  csapi.Storage
	resource resource.Resource[any]
	released bool
}

var storageMethods = map[string]lua.LGoFunc{
	"list_objects":              storageListObjects,
	"head_object":               storageHeadObject,
	"download_object":           storageDownloadObject,
	"upload_object":             storageUploadObject,
	"delete_objects":            storageDeleteObjects,
	"presigned_get_url":         storagePresignedGetURL,
	"presigned_put_url":         storagePresignedPutURL,
	"create_multipart_upload":   storageCreateMultipartUpload,
	"presigned_part_urls":       storagePresignedPartURLs,
	"complete_multipart_upload": storageCompleteMultipartUpload,
	"abort_multipart_upload":    storageAbortMultipartUpload,
	"open_reader":               storageOpenReader,
	"copy_object":               storageCopyObject,
	"release":                   storageRelease,
}

var storageMetamethods = map[string]lua.LGoFunc{
	"__tostring": storageToString,
}

func checkStorage(l *lua.LState, _ int) *storageWrapper {
	ud := l.CheckUserData(1)
	if wrapper, ok := ud.Value.(*storageWrapper); ok {
		return wrapper
	}
	l.ArgError(1, "cloudstorage.Storage expected")
	return nil
}

func apiGet(l *lua.LState) int {
	id := l.CheckString(1)
	if id == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "resource ID is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	ctx := l.Context()
	reg := resource.GetRegistry(ctx)
	if reg == nil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "resource registry not found").WithKind(lua.Internal).WithRetryable(false))
		return 2
	}

	resID := registry.ParseID(id)

	if !security.IsAllowed(ctx, "cloudstorage.get", resID.String(), nil) {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "not allowed to access cloud storage resource: "+resID.String()).WithKind(lua.PermissionDenied).WithRetryable(false))
		return 2
	}

	res, storageRes, err := rtresource.AcquireRegistryResource(ctx, reg, resID, resource.ModeNormal)
	if err != nil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, err.Error()).WithKind(lua.NotFound).WithRetryable(false))
		return 2
	}

	csRes, ok := storageRes.(csapi.Storage)
	if !ok {
		res.Release()
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "resource is not a cloud storage provider").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	wrapper := &storageWrapper{
		storage:  csRes,
		resource: res,
	}

	value.PushTypedUserData(l, wrapper, storageTypeName)
	l.Push(lua.LNil)
	return 2
}

func storageToString(l *lua.LState) int {
	l.Push(lua.LString("cloudstorage.Storage"))
	return 1
}

func storageRelease(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LTrue)
		return 1
	}

	if wrapper.resource != nil {
		wrapper.resource.Release()
		wrapper.resource = nil
	}

	wrapper.released = true
	l.Push(lua.LTrue)
	return 1
}

func storageListObjects(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	yield := AcquireListObjectsYield()
	yield.Storage = wrapper.storage

	if l.Get(2) != lua.LNil {
		optsTable := l.CheckTable(2)
		yield.Options = &csapi.ListObjectsOptions{}

		if prefix := optsTable.RawGetString("prefix"); prefix != lua.LNil {
			yield.Options.Prefix = prefix.String()
		}
		if maxKeys := optsTable.RawGetString("max_keys"); maxKeys != lua.LNil {
			yield.Options.MaxKeys = int(lua.LVAsNumber(maxKeys))
		}
		if token := optsTable.RawGetString("continuation_token"); token != lua.LNil {
			yield.Options.ContinuationToken = token.String()
		}
		if v := optsTable.RawGetString("include_owner"); v != lua.LNil {
			yield.Options.IncludeOwner = lua.LVAsBool(v)
		}
		if v := optsTable.RawGetString("include_versions"); v != lua.LNil {
			yield.Options.IncludeVersions = lua.LVAsBool(v)
		}
	}

	l.Push(yield)
	return -1
}

func storageHeadObject(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	key := l.CheckString(2)
	if key == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "key is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	yield := AcquireHeadObjectYield()
	yield.Storage = wrapper.storage
	yield.Key = key

	l.Push(yield)
	return -1
}

func storageDownloadObject(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	key := l.CheckString(2)
	if key == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "key is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	// V1 compatible: 3rd arg is writer (io.Writer userdata)
	ud := l.CheckUserData(3)
	writer, ok := ud.Value.(io.Writer)
	if !ok {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "third argument must implement io.Writer").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	yield := AcquireDownloadObjectYield()
	yield.Storage = wrapper.storage
	yield.Key = key
	yield.Writer = writer

	// V1 compatible: 4th arg is options
	if l.Get(4) != lua.LNil {
		optsTable := l.CheckTable(4)
		yield.Options = &csapi.DownloadOptions{}

		if rang := optsTable.RawGetString("range"); rang != lua.LNil {
			yield.Options.Range = rang.String()
		}
		if v := optsTable.RawGetString("if_match"); v != lua.LNil {
			yield.Options.IfMatch = v.String()
		}
		if v := optsTable.RawGetString("if_none_match"); v != lua.LNil {
			yield.Options.IfNoneMatch = v.String()
		}
	}

	l.Push(yield)
	return -1
}

func storageUploadObject(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	key := l.CheckString(2)
	if key == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "key is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	content := l.Get(3)
	if content == lua.LNil {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "content is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	yield := AcquireUploadObjectYield()
	yield.Storage = wrapper.storage
	yield.Key = key
	yield.Content = content

	if ud, ok := content.(*lua.LUserData); ok {
		if _, direct := ud.Value.(io.Reader); !direct {
			if rp, isProvider := ud.Value.(rtresource.ReaderProvider); isProvider {
				r, rerr := rp.GetReader(l.Context())
				if rerr != nil {
					ReleaseUploadObjectYield(yield)
					l.Push(lua.LNil)
					l.Push(lua.WrapErrorWithLua(l, rerr, "failed to get reader").WithKind(lua.Internal).WithRetryable(false))
					return 2
				}
				yield.ContentReader = r
			}
		}
	}

	if l.Get(4) != lua.LNil {
		optsTable := l.CheckTable(4)
		uo := &csapi.UploadOptions{}

		if v := optsTable.RawGetString("content_type"); v != lua.LNil {
			uo.ContentType = v.String()
		}
		if v := optsTable.RawGetString("cache_control"); v != lua.LNil {
			uo.CacheControl = v.String()
		}
		if v := optsTable.RawGetString("content_disposition"); v != lua.LNil {
			uo.ContentDisposition = v.String()
		}
		if v := optsTable.RawGetString("content_encoding"); v != lua.LNil {
			uo.ContentEncoding = v.String()
		}
		if v := optsTable.RawGetString("if_match"); v != lua.LNil {
			uo.IfMatch = v.String()
		}
		if v := optsTable.RawGetString("if_none_match"); v != lua.LNil {
			uo.IfNoneMatch = v.String()
		}
		// only_if_absent is a Lua-friendly alias for if_none_match = "*".
		// When true it wins over an explicit if_none_match string.
		if v := optsTable.RawGetString("only_if_absent"); v != lua.LNil && lua.LVAsBool(v) {
			uo.IfNoneMatch = "*"
		}
		if v := optsTable.RawGetString("metadata"); v != lua.LNil {
			if mt, ok := v.(*lua.LTable); ok {
				uo.Metadata = make(map[string]string, mt.Len())
				mt.ForEach(func(k, mv lua.LValue) {
					if ks, kok := k.(lua.LString); kok {
						uo.Metadata[string(ks)] = mv.String()
					}
				})
			}
		}
		if v := optsTable.RawGetString("headers"); v != lua.LNil {
			if ht, ok := v.(*lua.LTable); ok {
				uo.Headers = make(map[string]string, ht.Len())
				ht.ForEach(func(k, hv lua.LValue) {
					if ks, kok := k.(lua.LString); kok {
						uo.Headers[string(ks)] = hv.String()
					}
				})
			}
		}
		yield.Options = uo
	}

	l.Push(yield)
	return -1
}

func storageCopyObject(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	srcKey := l.CheckString(2)
	if srcKey == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "source key is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}
	dstKey := l.CheckString(3)
	if dstKey == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "destination key is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	var opts *csapi.CopyOptions
	if l.Get(4) != lua.LNil {
		optsTable := l.CheckTable(4)
		opts = &csapi.CopyOptions{}

		if v := optsTable.RawGetString("metadata_directive"); v != lua.LNil {
			directive := csapi.MetadataDirective(v.String())
			if directive != csapi.MetadataDirectiveCopy && directive != csapi.MetadataDirectiveReplace {
				l.Push(lua.LNil)
				l.Push(lua.NewLuaError(l, "metadata_directive must be \"COPY\" or \"REPLACE\"").WithKind(lua.Invalid).WithRetryable(false))
				return 2
			}
			opts.MetadataDirective = directive
		}
		if v := optsTable.RawGetString("content_type"); v != lua.LNil {
			opts.ContentType = v.String()
		}
		if v := optsTable.RawGetString("if_match"); v != lua.LNil {
			opts.IfMatch = v.String()
		}
		if v := optsTable.RawGetString("if_none_match"); v != lua.LNil {
			opts.IfNoneMatch = v.String()
		}
		if v := optsTable.RawGetString("metadata"); v != lua.LNil {
			if mt, ok := v.(*lua.LTable); ok {
				opts.Metadata = make(map[string]string, mt.Len())
				mt.ForEach(func(k, mv lua.LValue) {
					if ks, kok := k.(lua.LString); kok {
						opts.Metadata[string(ks)] = mv.String()
					}
				})
			}
		}
	}

	yield := AcquireCopyObjectYield()
	yield.Storage = wrapper.storage
	yield.SrcKey = srcKey
	yield.DstKey = dstKey
	yield.Options = opts

	l.Push(yield)
	return -1
}

// A batch must contain exactly the keys 1..n. Count live fields for tables
// with a hash part so named fields and sparse integer keys cannot be lost.
func denseArrayLength(t *lua.LTable) (int, bool) {
	var n int
	if len(t.Strdict) == 0 && len(t.Dict) == 0 {
		n = t.Len()
	} else {
		t.ForEach(func(_, _ lua.LValue) { n++ })
	}
	for i := 1; i <= n; i++ {
		if t.RawGetInt(i) == lua.LNil {
			return 0, false
		}
	}
	return n, true
}

func storageDeleteObjects(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	keysTable := l.CheckTable(2)
	n, dense := denseArrayLength(keysTable)
	if !dense {
		return pushInvalid(l, "keys must be a dense array")
	}
	keys := make([]string, n)
	for i := range keys {
		key, ok := keysTable.RawGetInt(i + 1).(lua.LString)
		if !ok || key == "" {
			return pushInvalid(l, "keys must contain non-empty strings")
		}
		keys[i] = string(key)
	}

	yield := AcquireDeleteObjectsYield()
	yield.Storage = wrapper.storage
	yield.Keys = keys

	l.Push(yield)
	return -1
}

func storagePresignedGetURL(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	key := l.CheckString(2)
	if key == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "key is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	yield := AcquirePresignedGetURLYield()
	yield.Storage = wrapper.storage
	yield.Key = key

	if l.Get(3) != lua.LNil {
		optsTable := l.CheckTable(3)
		if exp := optsTable.RawGetString("expiration"); exp != lua.LNil {
			yield.Expiration = int64(lua.LVAsNumber(exp))
		}
	}

	l.Push(yield)
	return -1
}

func storagePresignedPutURL(l *lua.LState) int {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return 0
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	key := l.CheckString(2)
	if key == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "key is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	yield := AcquirePresignedPutURLYield()
	yield.Storage = wrapper.storage
	yield.Key = key

	if l.Get(3) != lua.LNil {
		optsTable := l.CheckTable(3)
		if exp := optsTable.RawGetString("expiration"); exp != lua.LNil {
			yield.Expiration = int64(lua.LVAsNumber(exp))
		}
		if ct := optsTable.RawGetString("content_type"); ct != lua.LNil {
			yield.ContentType = ct.String()
		}
		if cl := optsTable.RawGetString("content_length"); cl != lua.LNil {
			yield.ContentLength = int64(lua.LVAsNumber(cl))
		}
	}

	l.Push(yield)
	return -1
}

func checkStorageAndKey(l *lua.LState) (*storageWrapper, string, bool) {
	wrapper := checkStorage(l, 1)
	if wrapper == nil {
		return nil, "", false
	}

	if wrapper.released {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "storage has been released").WithKind(lua.Invalid).WithRetryable(false))
		return nil, "", false
	}

	key := l.CheckString(2)
	if key == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "key is required").WithKind(lua.Invalid).WithRetryable(false))
		return nil, "", false
	}

	return wrapper, key, true
}

func stringMap(t *lua.LTable) map[string]string {
	out := make(map[string]string, t.Len())
	t.ForEach(func(k, mv lua.LValue) {
		if ks, ok := k.(lua.LString); ok {
			out[string(ks)] = mv.String()
		}
	})
	return out
}

func boundedInteger(v lua.LValue, minValue, maxValue int64) (int64, bool) {
	switch n := v.(type) {
	case lua.LInteger:
		i := int64(n)
		return i, i >= minValue && i <= maxValue
	case lua.LNumber:
		f := float64(n)
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < float64(minValue) || f > float64(maxValue) {
			return 0, false
		}
		return int64(f), true
	default:
		return 0, false
	}
}

func pushInvalid(l *lua.LState, message string) int {
	l.Push(lua.LNil)
	l.Push(lua.NewLuaError(l, message).WithKind(lua.Invalid).WithRetryable(false))
	return 2
}

// Empty ETags and an explicitly disabled only_if_absent request an unconditional upload.
func hasUploadCondition(opts *lua.LTable) bool {
	for _, key := range [...]string{"if_match", "if_none_match"} {
		if v := opts.RawGetString(key); v != lua.LNil && v != lua.LString("") {
			return true
		}
	}
	v := opts.RawGetString("only_if_absent")
	return v != lua.LNil && v != lua.LFalse
}

func storageCreateMultipartUpload(l *lua.LState) int {
	wrapper, key, ok := checkStorageAndKey(l)
	if !ok {
		return 2
	}

	var options *csapi.CreateMultipartUploadOptions

	if l.Get(3) != lua.LNil {
		optsTable := l.CheckTable(3)
		if hasUploadCondition(optsTable) {
			return pushInvalid(l, "multipart creation does not support conditional writes")
		}
		options = &csapi.CreateMultipartUploadOptions{}

		if v := optsTable.RawGetString("content_type"); v != lua.LNil {
			options.ContentType = v.String()
		}
		if v := optsTable.RawGetString("cache_control"); v != lua.LNil {
			options.CacheControl = v.String()
		}
		if v := optsTable.RawGetString("content_disposition"); v != lua.LNil {
			options.ContentDisposition = v.String()
		}
		if v := optsTable.RawGetString("content_encoding"); v != lua.LNil {
			options.ContentEncoding = v.String()
		}
		if v := optsTable.RawGetString("metadata"); v != lua.LNil {
			t, tok := v.(*lua.LTable)
			if !tok {
				return pushInvalid(l, "metadata must be a table")
			}
			options.Metadata = stringMap(t)
		}
		if v := optsTable.RawGetString("headers"); v != lua.LNil {
			t, tok := v.(*lua.LTable)
			if !tok {
				return pushInvalid(l, "headers must be a table")
			}
			options.Headers = stringMap(t)
		}
	}

	yield := AcquireCreateMultipartUploadYield()
	yield.Storage = wrapper.storage
	yield.Key = key
	yield.Options = options
	l.Push(yield)
	return -1
}

func storagePresignedPartURLs(l *lua.LState) int {
	wrapper, key, ok := checkStorageAndKey(l)
	if !ok {
		return 2
	}

	uploadID := l.CheckString(3)
	if uploadID == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "upload_id is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	optsTable := l.CheckTable(4)

	partsValue := optsTable.RawGetString("parts")
	countValue := optsTable.RawGetString("count")
	if (partsValue == lua.LNil) == (countValue == lua.LNil) {
		return pushInvalid(l, "options must set exactly one of parts or count")
	}

	var partNumbers []int32
	if partsValue != lua.LNil {
		pt, ok := partsValue.(*lua.LTable)
		if !ok {
			return pushInvalid(l, "parts must be an array of part numbers")
		}
		n, dense := denseArrayLength(pt)
		if !dense {
			return pushInvalid(l, "parts must be an array of part numbers")
		}
		if n == 0 || n > csapi.MaxPresignPartBatch {
			return pushInvalid(l, "parts must contain between 1 and 1000 part numbers")
		}
		partNumbers = make([]int32, 0, n)
		seen := make(map[int32]struct{}, n)
		for i := 1; i <= n; i++ {
			part, valid := boundedInteger(pt.RawGetInt(i), 1, csapi.MaxPartNumber)
			if !valid {
				return pushInvalid(l, "parts must contain integer part numbers from 1 to 10000")
			}
			partNumber := int32(part)
			if _, duplicate := seen[partNumber]; duplicate {
				return pushInvalid(l, "parts must not contain duplicate part numbers")
			}
			seen[partNumber] = struct{}{}
			partNumbers = append(partNumbers, partNumber)
		}
	} else {
		countValue, valid := boundedInteger(countValue, 1, csapi.MaxPresignPartBatch)
		if !valid {
			return pushInvalid(l, "count must be an integer from 1 to 1000")
		}
		count := int(countValue)
		partNumbers = make([]int32, count)
		for i := range partNumbers {
			partNumbers[i] = int32(i + 1)
		}
	}

	yield := AcquirePresignedPartURLsYield()
	yield.Storage = wrapper.storage
	yield.Key = key
	yield.UploadID = uploadID
	yield.Options = &csapi.PresignedUploadPartOptions{PartNumbers: partNumbers}
	if v := optsTable.RawGetString("headers"); v != lua.LNil {
		t, tok := v.(*lua.LTable)
		if !tok {
			ReleasePresignedPartURLsYield(yield)
			return pushInvalid(l, "headers must be a table")
		}
		yield.Options.Headers = stringMap(t)
	}

	if exp := optsTable.RawGetString("expiration"); exp != lua.LNil {
		seconds, valid := boundedInteger(exp, 1, int64(math.MaxInt64/time.Second))
		if !valid {
			ReleasePresignedPartURLsYield(yield)
			return pushInvalid(l, "expiration must be a positive integer number of seconds")
		}
		yield.Expiration = seconds
	}

	l.Push(yield)
	return -1
}

func storageCompleteMultipartUpload(l *lua.LState) int {
	wrapper, key, ok := checkStorageAndKey(l)
	if !ok {
		return 2
	}

	uploadID := l.CheckString(3)
	if uploadID == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "upload_id is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	partsTable := l.CheckTable(4)
	n, dense := denseArrayLength(partsTable)
	if !dense {
		return pushInvalid(l, "parts must be a dense array")
	}
	if n > csapi.MaxPartNumber {
		return pushInvalid(l, "at most 10000 completed parts are allowed")
	}
	parts := make([]csapi.CompletedPart, 0, n)
	seen := make(map[int32]struct{}, n)
	for i := 1; i <= n; i++ {
		entry, tok := partsTable.RawGetInt(i).(*lua.LTable)
		if !tok {
			return pushInvalid(l, "parts must be an array of {part_number, etag} tables")
		}
		part, valid := boundedInteger(entry.RawGetString("part_number"), 1, csapi.MaxPartNumber)
		if !valid {
			return pushInvalid(l, "part_number must be an integer from 1 to 10000")
		}
		partNumber := int32(part)
		if _, duplicate := seen[partNumber]; duplicate {
			return pushInvalid(l, "parts must not contain duplicate part numbers")
		}
		seen[partNumber] = struct{}{}
		etag, valid := entry.RawGetString("etag").(lua.LString)
		if !valid || etag == "" {
			return pushInvalid(l, "etag must be a non-empty string")
		}
		parts = append(parts, csapi.CompletedPart{
			PartNumber: partNumber,
			ETag:       string(etag),
		})
	}
	if len(parts) == 0 {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "at least one completed part is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	yield := AcquireCompleteMultipartUploadYield()
	yield.Storage = wrapper.storage
	yield.Key = key
	yield.UploadID = uploadID
	yield.Parts = parts

	l.Push(yield)
	return -1
}

func storageAbortMultipartUpload(l *lua.LState) int {
	wrapper, key, ok := checkStorageAndKey(l)
	if !ok {
		return 2
	}

	uploadID := l.CheckString(3)
	if uploadID == "" {
		l.Push(lua.LNil)
		l.Push(lua.NewLuaError(l, "upload_id is required").WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}

	yield := AcquireAbortMultipartUploadYield()
	yield.Storage = wrapper.storage
	yield.Key = key
	yield.UploadID = uploadID

	l.Push(yield)
	return -1
}

func storageOpenReader(l *lua.LState) int {
	wrapper, key, ok := checkStorageAndKey(l)
	if !ok {
		return 2
	}

	var (
		blockSize   int64
		cacheBlocks int
	)
	if l.Get(3) != lua.LNil {
		optsTable := l.CheckTable(3)
		if v := optsTable.RawGetString("block_size"); v != lua.LNil {
			var valid bool
			blockSize, valid = boundedInteger(v, minReaderBlockSize, maxReaderBlockSize)
			if !valid {
				l.Push(lua.LNil)
				l.Push(lua.NewLuaError(l, "block_size must be an integer from 64 KiB to 128 MiB").WithKind(lua.Invalid).WithRetryable(false))
				return 2
			}
		}
		if v := optsTable.RawGetString("cache_blocks"); v != lua.LNil {
			blocks, valid := boundedInteger(v, 1, csapi.MaxReaderCacheBlocks)
			if !valid {
				l.Push(lua.LNil)
				l.Push(lua.NewLuaError(l, "cache_blocks must be an integer from 1 to 64").WithKind(lua.Invalid).WithRetryable(false))
				return 2
			}
			cacheBlocks = int(blocks)
		}
	}
	effectiveBlockSize := blockSize
	if effectiveBlockSize == 0 {
		effectiveBlockSize = csapi.DefaultReaderBlockSize
	}
	effectiveCacheBlocks := cacheBlocks
	if effectiveCacheBlocks == 0 {
		effectiveCacheBlocks = csapi.DefaultReaderCacheBlocks
	}
	if effectiveBlockSize*int64(effectiveCacheBlocks) > csapi.MaxReaderCacheBytes {
		return pushInvalid(l, "reader cache may not exceed 256 MiB")
	}

	yield := AcquireOpenReaderYield()
	yield.Storage = wrapper.storage
	yield.Key = key
	yield.BlockSize = blockSize
	yield.CacheBlocks = cacheBlocks

	l.Push(yield)
	return -1
}
