package move

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// emptySHA256 is the payload hash of a request with no body.
const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// S3 reads the blob store of a PDS that keeps its blobs in an S3 bucket,
// with the settings from its pds.env. It only lists and reads, with requests
// signed by AWS Signature Version 4, which R2, MinIO and the others accept.
type S3 struct {
	Endpoint  *url.URL
	Region    string
	Bucket    string
	AccessKey string
	SecretKey string
	PathStyle bool
	HTTP      *http.Client
	now       func() time.Time
}

// S3FromEnv builds the reader from pds.env, nil when the PDS keeps its blobs
// on disk.
func S3FromEnv(env map[string]string) (*S3, error) {
	bucket := env["PDS_BLOBSTORE_S3_BUCKET"]
	if bucket == "" {
		return nil, nil
	}
	region := env["PDS_BLOBSTORE_S3_REGION"]
	if region == "" {
		region = "us-east-1"
	}
	endpoint := env["PDS_BLOBSTORE_S3_ENDPOINT"]
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("PDS_BLOBSTORE_S3_ENDPOINT is not a URL: %q", endpoint)
	}
	s := &S3{
		Endpoint:  u,
		Region:    region,
		Bucket:    bucket,
		AccessKey: env["PDS_BLOBSTORE_S3_ACCESS_KEY_ID"],
		SecretKey: env["PDS_BLOBSTORE_S3_SECRET_ACCESS_KEY"],
		PathStyle: strings.EqualFold(env["PDS_BLOBSTORE_S3_FORCE_PATH_STYLE"], "true") || env["PDS_BLOBSTORE_S3_FORCE_PATH_STYLE"] == "1",
	}
	if s.AccessKey == "" || s.SecretKey == "" {
		return nil, errors.New("pds.env sets PDS_BLOBSTORE_S3_BUCKET without PDS_BLOBSTORE_S3_ACCESS_KEY_ID and PDS_BLOBSTORE_S3_SECRET_ACCESS_KEY")
	}
	return s, nil
}

// Object is one key in the bucket.
type Object struct {
	Key  string
	Size int64
}

// List returns every key under prefix, following continuation tokens.
func (s *S3) List(ctx context.Context, prefix string) ([]Object, error) {
	var objects []Object
	token := ""
	for {
		query := url.Values{"list-type": {"2"}, "prefix": {prefix}, "max-keys": {"1000"}}
		if token != "" {
			query.Set("continuation-token", token)
		}
		res, err := s.do(ctx, "", query)
		if err != nil {
			return nil, err
		}
		var page struct {
			Contents []struct {
				Key  string `xml:"Key"`
				Size int64  `xml:"Size"`
			} `xml:"Contents"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(res.Body).Decode(&page)
		res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("the bucket's listing could not be read: %w", err)
		}
		for _, c := range page.Contents {
			objects = append(objects, Object{Key: c.Key, Size: c.Size})
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return objects, nil
		}
		token = page.NextContinuationToken
	}
}

// stallTimeout is how long a read from the bucket may go without a byte
// before it is given up, so a connection that stops sending mid-body ends in
// an error the caller retries.
var stallTimeout = time.Minute

// Get opens one object. The caller closes it.
func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	res, err := s.do(ctx, key, nil)
	if err != nil {
		cancel()
		return nil, 0, err
	}
	return newStallReader(res.Body, cancel, stallTimeout), res.ContentLength, nil
}

// stallReader cancels its request when no byte arrives for the timeout.
type stallReader struct {
	body    io.ReadCloser
	cancel  context.CancelFunc
	timeout time.Duration
	timer   *time.Timer
	stalled chan struct{}
}

func newStallReader(body io.ReadCloser, cancel context.CancelFunc, timeout time.Duration) *stallReader {
	r := &stallReader{body: body, cancel: cancel, timeout: timeout, stalled: make(chan struct{})}
	r.timer = time.AfterFunc(timeout, func() {
		close(r.stalled)
		cancel()
	})
	return r
}

func (r *stallReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	select {
	case <-r.stalled:
		return n, fmt.Errorf("the blob bucket sent nothing for %s", r.timeout)
	default:
	}
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	return n, err
}

func (r *stallReader) Close() error {
	r.timer.Stop()
	r.cancel()
	return r.body.Close()
}

func (s *S3) do(ctx context.Context, key string, query url.Values) (*http.Response, error) {
	u := *s.Endpoint
	u.RawQuery = ""
	base := strings.TrimRight(u.Path, "/")
	if s.PathStyle {
		u.Path = base + "/" + s.Bucket + "/" + key
	} else {
		u.Host = s.Bucket + "." + u.Host
		u.Path = base + "/" + key
	}
	u.RawPath = uriEncode(u.Path, false)
	if query != nil {
		u.RawQuery = canonicalQuery(query)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	s.sign(req, emptySHA256)

	client := s.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the blob bucket could not be reached: %w", err)
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		var failure struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		}
		_ = xml.Unmarshal(raw, &failure)
		if failure.Code != "" {
			return nil, fmt.Errorf("the blob bucket answered %d: %s %s", res.StatusCode, failure.Code, failure.Message)
		}
		return nil, fmt.Errorf("the blob bucket answered %d", res.StatusCode)
	}
	return res, nil
}

// sign adds the Signature Version 4 headers for a request with the given
// payload hash.
func (s *S3) sign(req *http.Request, payloadHash string) {
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	t := now().UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)

	names := []string{"host"}
	values := map[string]string{"host": req.URL.Host}
	for name, v := range req.Header {
		lower := strings.ToLower(name)
		if lower == "authorization" {
			continue
		}
		names = append(names, lower)
		values[lower] = strings.Join(strings.Fields(strings.Join(v, ",")), " ")
	}
	sort.Strings(names)
	var headers strings.Builder
	for _, name := range names {
		headers.WriteString(name + ":" + values[name] + "\n")
	}
	signed := strings.Join(names, ";")

	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	canonical := strings.Join([]string{req.Method, path, req.URL.RawQuery, headers.String(), signed, payloadHash}, "\n")

	scope := day + "/" + s.Region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hexSHA256(canonical)

	key := hmacSHA256([]byte("AWS4"+s.SecretKey), day)
	key = hmacSHA256(key, s.Region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(key, toSign))

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.AccessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+signature)
}

// canonicalQuery sorts and encodes a query the way Signature Version 4 does.
func canonicalQuery(query url.Values) string {
	keys := make([]string, 0, len(query))
	for k := range query {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), query[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	return strings.Join(parts, "&")
}

// uriEncode encodes everything but unreserved characters, and the slash
// too when encodeSlash is set.
func uriEncode(value string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteString("%" + strings.ToUpper(strconv.FormatInt(int64(c)|0x100, 16)[1:]))
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(data))
	return mac.Sum(nil)
}

func hexSHA256(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}
