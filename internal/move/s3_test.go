package move

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// The GET Object example from AWS's Signature Version 4 documentation.
func TestS3SignsLikeAWS(t *testing.T) {
	endpoint, _ := url.Parse("https://s3.amazonaws.com")
	s := &S3{
		Endpoint:  endpoint,
		Region:    "us-east-1",
		Bucket:    "examplebucket",
		AccessKey: "AKIAIOSFODNN7EXAMPLE",
		SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		now:       func() time.Time { return time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC) },
	}
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	s.sign(req, emptySHA256)

	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization\n got %s\nwant %s", got, want)
	}
}

func TestS3FromEnv(t *testing.T) {
	if s, err := S3FromEnv(map[string]string{"PDS_BLOBSTORE_DISK_LOCATION": "/pds/blocks"}); s != nil || err != nil {
		t.Fatalf("a disk store gave %v, %v", s, err)
	}
	if _, err := S3FromEnv(map[string]string{"PDS_BLOBSTORE_S3_BUCKET": "b"}); err == nil {
		t.Fatal("a bucket without keys was accepted")
	}
	s, err := S3FromEnv(map[string]string{"PDS_BLOBSTORE_S3_BUCKET": "b", "PDS_BLOBSTORE_S3_ACCESS_KEY_ID": "k", "PDS_BLOBSTORE_S3_SECRET_ACCESS_KEY": "s"})
	if err != nil || s.Endpoint.String() != "https://s3.us-east-1.amazonaws.com" || s.PathStyle {
		t.Fatalf("defaults: %+v %v", s, err)
	}
}

// fakeBucket serves ListObjectsV2 in pages of one, and the objects, to
// requests carrying a signature for its access key.
type fakeBucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	gets    int
}

func (b *fakeBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=key/") {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/blobs/")
	b.mu.Lock()
	defer b.mu.Unlock()
	if path != "" {
		body, ok := b.objects[path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b.gets++
		w.Write(body)
		return
	}

	type content struct {
		Key  string `xml:"Key"`
		Size int    `xml:"Size"`
	}
	var keys []string
	for k := range b.objects {
		if strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	start := 0
	if token := r.URL.Query().Get("continuation-token"); token != "" {
		fmt.Sscanf(token, "%d", &start)
	}
	page := struct {
		XMLName               xml.Name  `xml:"ListBucketResult"`
		Contents              []content `xml:"Contents"`
		IsTruncated           bool      `xml:"IsTruncated"`
		NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
	}{}
	if start < len(keys) {
		page.Contents = []content{{Key: keys[start], Size: len(b.objects[keys[start]])}}
	}
	if start+1 < len(keys) {
		page.IsTruncated = true
		page.NextContinuationToken = fmt.Sprint(start + 1)
	}
	xml.NewEncoder(w).Encode(page)
}

func TestPrecopyCopiesBlobsFromTheBucketOnce(t *testing.T) {
	first, second := []byte("first picture"), []byte("second picture")
	bucket := &fakeBucket{objects: map[string][]byte{
		"blocks/" + testDID + "/" + blobCID(first):                    first,
		"blocks/" + testDID + "/" + blobCID(second):                   second,
		"tmp/" + testDID + "/upload-in-progress":                      []byte("partial"),
		"quarantine/" + testDID + "/" + blobCID([]byte("taken down")): []byte("taken down"),
	}}
	server := httptest.NewServer(bucket)
	t.Cleanup(server.Close)

	w := newWorldWithEnv(t, "PDS_BLOBSTORE_S3_BUCKET=blobs\nPDS_BLOBSTORE_S3_ENDPOINT="+server.URL+"\nPDS_BLOBSTORE_S3_FORCE_PATH_STYLE=true\nPDS_BLOBSTORE_S3_ACCESS_KEY_ID=key\nPDS_BLOBSTORE_S3_SECRET_ACCESS_KEY=secret\n")

	if err := w.mover.Precopy(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	if len(w.blobs.objects) != 2 || bucket.gets != 2 {
		t.Fatalf("stored %d blobs from %d reads:\n%s", len(w.blobs.objects), bucket.gets, w.out)
	}
	if w.plane.report.Blobstore != "s3" {
		t.Fatalf("reported blob store %q", w.plane.report.Blobstore)
	}

	w.out.Reset()
	if err := w.mover.Precopy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.out.String(), "2 found, 0 to upload") || bucket.gets != 2 {
		t.Fatalf("second run read %d blobs:\n%s", bucket.gets, w.out)
	}
}

func TestPrecopySaysWhatTheBucketAnswered(t *testing.T) {
	server := httptest.NewServer(&fakeBucket{objects: map[string][]byte{}})
	t.Cleanup(server.Close)

	w := newWorldWithEnv(t, "PDS_BLOBSTORE_S3_BUCKET=blobs\nPDS_BLOBSTORE_S3_ENDPOINT="+server.URL+"\nPDS_BLOBSTORE_S3_FORCE_PATH_STYLE=true\nPDS_BLOBSTORE_S3_ACCESS_KEY_ID=wrong\nPDS_BLOBSTORE_S3_SECRET_ACCESS_KEY=secret\n")

	err := w.mover.Precopy(context.Background())
	if err == nil || !strings.Contains(err.Error(), "403: AccessDenied") {
		t.Fatalf("got %v", err)
	}
}

// failFirstBlob fails the first blob upload, as a dropped connection would.
type failFirstBlob struct {
	mu     sync.Mutex
	failed bool
}

func (f *failFirstBlob) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	fail := !f.failed && r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/blobs/")
	f.failed = f.failed || fail
	f.mu.Unlock()
	if fail {
		return nil, fmt.Errorf("connection reset")
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestARetriedUploadDoesNotReadTheBucketAgain(t *testing.T) {
	first, second := []byte("first picture"), []byte("second picture")
	bucket := &fakeBucket{objects: map[string][]byte{
		"blocks/" + testDID + "/" + blobCID(first):  first,
		"blocks/" + testDID + "/" + blobCID(second): second,
	}}
	server := httptest.NewServer(bucket)
	t.Cleanup(server.Close)

	w := newWorldWithEnv(t, "PDS_BLOBSTORE_S3_BUCKET=blobs\nPDS_BLOBSTORE_S3_ENDPOINT="+server.URL+"\nPDS_BLOBSTORE_S3_FORCE_PATH_STYLE=true\nPDS_BLOBSTORE_S3_ACCESS_KEY_ID=key\nPDS_BLOBSTORE_S3_SECRET_ACCESS_KEY=secret\n")
	w.mover.Client.HTTP = &http.Client{Transport: &failFirstBlob{}}

	if err := w.mover.Precopy(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, w.out)
	}
	if len(w.blobs.objects) != 2 || bucket.gets != 2 {
		t.Fatalf("stored %d blobs from %d reads", len(w.blobs.objects), bucket.gets)
	}
}

// stallingBucket sends the first half of the first object it is asked for and
// then stops sending, as a connection that goes quiet mid-body does. Later
// requests get the whole object.
type stallingBucket struct {
	fakeBucket
	stalled chan struct{}
	once    sync.Once
}

func (b *stallingBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/blobs/")
	stall := false
	if path != "" {
		b.once.Do(func() { stall = true })
	}
	if !stall {
		b.fakeBucket.ServeHTTP(w, r)
		return
	}
	b.mu.Lock()
	body := b.objects[path]
	b.gets++
	b.mu.Unlock()
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	w.Write(body[:len(body)/2])
	w.(http.Flusher).Flush()
	select {
	case <-r.Context().Done():
	case <-b.stalled:
	}
}

func TestPrecopyRetriesABucketReadThatStopsSending(t *testing.T) {
	defer func(d time.Duration) { stallTimeout = d }(stallTimeout)
	stallTimeout = 100 * time.Millisecond
	defer func(d time.Duration) { retryDelay = d }(retryDelay)
	retryDelay = time.Millisecond

	picture := []byte("a picture that stops halfway")
	bucket := &stallingBucket{stalled: make(chan struct{})}
	bucket.objects = map[string][]byte{"blocks/" + testDID + "/" + blobCID(picture): picture}
	server := httptest.NewServer(bucket)
	t.Cleanup(func() { close(bucket.stalled); server.Close() })

	w := newWorldWithEnv(t, "PDS_BLOBSTORE_S3_BUCKET=blobs\nPDS_BLOBSTORE_S3_ENDPOINT="+server.URL+"\nPDS_BLOBSTORE_S3_FORCE_PATH_STYLE=true\nPDS_BLOBSTORE_S3_ACCESS_KEY_ID=key\nPDS_BLOBSTORE_S3_SECRET_ACCESS_KEY=secret\n")

	done := make(chan error, 1)
	go func() { done <- w.mover.Precopy(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%v\n%s", err, w.out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("precopy still waiting on a read that stopped sending")
	}
	if len(w.blobs.objects) != 1 || bucket.gets != 2 {
		t.Fatalf("stored %d blobs from %d reads", len(w.blobs.objects), bucket.gets)
	}
}

func TestABucketReadThatKeepsSendingIsNotCutOff(t *testing.T) {
	defer func(d time.Duration) { stallTimeout = d }(stallTimeout)
	stallTimeout = 100 * time.Millisecond

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for range 6 {
			w.Write([]byte("chunk "))
			w.(http.Flusher).Flush()
			time.Sleep(50 * time.Millisecond)
		}
	}))
	t.Cleanup(server.Close)

	endpoint, _ := url.Parse(server.URL)
	s := &S3{Endpoint: endpoint, Region: "auto", Bucket: "blobs", AccessKey: "key", SecretKey: "secret", PathStyle: true}
	body, _, err := s.Get(context.Background(), "blocks/a")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || string(got) != strings.Repeat("chunk ", 6) {
		t.Fatalf("read %q, %v", got, err)
	}
}
