// SPDX-License-Identifier: MPL-2.0

package s3

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/cloudstorage"
)

func TestVersionListingResumesWithinKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/xml")
		switch {
		case q.Get("key-marker") == "":
			io.WriteString(w, `<ListVersionsResult><IsTruncated>true</IsTruncated><NextKeyMarker>reports/a + b</NextKeyMarker><NextVersionIdMarker>v+/=</NextVersionIdMarker><Version><Key>reports/a + b</Key><VersionId>v+/=</VersionId></Version></ListVersionsResult>`)
		case q.Get("key-marker") == "reports/a + b" && q.Get("version-id-marker") == "v+/=":
			io.WriteString(w, `<ListVersionsResult><IsTruncated>false</IsTruncated><Version><Key>reports/a + b</Key><VersionId>older</VersionId></Version></ListVersionsResult>`)
		default:
			t.Errorf("wrong markers: %v", q)
			io.WriteString(w, `<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`)
		}
	}))
	defer server.Close()
	s := newErrorTestStorage(t, server.URL, server.Client())
	opts := &cloudstorage.ListObjectsOptions{IncludeVersions: true, MaxKeys: 1, Prefix: "reports/"}
	first, err := s.ListObjects(context.Background(), opts)
	require.NoError(t, err)
	require.True(t, first.IsTruncated)
	require.NotEmpty(t, first.NextContinuationToken)
	opts.ContinuationToken = first.NextContinuationToken
	second, err := s.ListObjects(context.Background(), opts)
	require.NoError(t, err)
	require.Len(t, second.Objects, 1)
	require.Equal(t, "older", second.Objects[0].VersionID)
	require.False(t, second.IsTruncated)
	require.Empty(t, second.NextContinuationToken)
}

func TestVersionLegacyMarkers(t *testing.T) {
	for _, key := range []string{"a/b", "wippy-s3-v1:legacy", "wippy-s3-v1:bad.token!"} {
		k, v := versionMarkers(key)
		require.Equal(t, key, *k)
		require.Nil(t, v)
	}
}

func TestVersionCursorEscapesKeyThatLooksLikeToken(t *testing.T) {
	key := versionCursor("a", "b")
	k, v := versionMarkers(versionCursor(key, ""))
	require.Equal(t, key, *k)
	require.Nil(t, v)
}

func TestVersionListingAcceptsSavedLiteralKey(t *testing.T) {
	const key = "wippy-s3-v1:YQ.Yg"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("key-marker") != key || q.Has("version-id-marker") {
			t.Errorf("saved literal key changed in request: %v", q)
		}
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, "<ListVersionsResult/>")
	}))
	defer server.Close()

	s := newErrorTestStorage(t, server.URL, server.Client())
	_, err := s.ListObjects(context.Background(), &cloudstorage.ListObjectsOptions{
		IncludeVersions: true, ContinuationToken: key,
	})
	require.NoError(t, err)
}
