package move

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Slot is what the control plane says about the import slot.
type Slot struct {
	Slot      string   `json:"slot"`
	Hostname  string   `json:"hostname"`
	Phase     string   `json:"phase"`
	Error     string   `json:"error"`
	Version   string   `json:"version"`
	UploadURL string   `json:"upload_url"`
	SealKey   string   `json:"seal_key"`
	Records   []Record `json:"records"`
	// HostnameProof is the TXT record the switch over waits on, until it
	// proves the hostname belongs to the team.
	HostnameProof *Record `json:"hostname_proof"`
	ExpiresAt     string  `json:"expires_at"`
	Progress      []struct {
		At      string `json:"at"`
		Message string `json:"message"`
	} `json:"progress"`
}

// Record is a DNS record that sends the hostname to Protobase once the
// server runs there.
type Record struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Report is what the tool found on this machine.
type Report struct {
	Hostname  string `json:"hostname"`
	Version   string `json:"version"`
	Accounts  int    `json:"accounts"`
	DataBytes int64  `json:"data_bytes"`
	BlobBytes int64  `json:"blob_bytes"`
	BlobCount int    `json:"blob_count"`
	Blobstore string `json:"blobstore"`
}

// Client talks to the control plane and to the edge the uploads go to.
type Client struct {
	API       string
	UploadURL string
	Token     string
	HTTP      *http.Client

	// OnSent, when set, is told how many bytes of an upload were read. An
	// attempt that fails takes its bytes back, so a retry is not counted
	// twice.
	OnSent func(bytes int64)
}

func (c *Client) Slot(ctx context.Context) (*Slot, error) {
	var slot Slot
	return &slot, c.api(ctx, http.MethodGet, "", nil, &slot)
}

func (c *Client) Report(ctx context.Context, report Report) (*Slot, error) {
	var slot Slot
	return &slot, c.api(ctx, http.MethodPost, "/report", report, &slot)
}

func (c *Client) Import(ctx context.Context, sealedEnv string, repos int) (*Slot, error) {
	var slot Slot
	return &slot, c.api(ctx, http.MethodPost, "/import", map[string]any{"sealed_env": sealedEnv, "repos": repos}, &slot)
}

// Progress reports how a precopy or cutover run stands.
func (c *Client) Progress(ctx context.Context, progress Progress) error {
	return c.api(ctx, http.MethodPost, "/progress", progress, nil)
}

func (c *Client) Rollback(ctx context.Context) (*Slot, error) {
	var slot Slot
	return &slot, c.api(ctx, http.MethodPost, "/rollback", nil, &slot)
}

func (c *Client) api(ctx context.Context, method, path string, body, into any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.API, "/")+"/api/move"+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("Protobase could not be reached: %w", err)
	}
	defer res.Body.Close()
	return decode(res, into)
}

// StagedFile is a database file the edge holds.
type StagedFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

func (c *Client) StagedFiles(ctx context.Context) ([]StagedFile, error) {
	var list struct {
		Files []StagedFile `json:"files"`
	}
	res, err := c.edge(ctx, http.MethodGet, "/files", nil, 0, nil)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if err := decode(res, &list); err != nil {
		return nil, err
	}
	return list.Files, nil
}

func (c *Client) PutFile(ctx context.Context, rel, local, sum string) error {
	return c.putLocal(ctx, "/files/"+rel, local, map[string]string{"X-Content-SHA256": sum})
}

func (c *Client) DeleteFile(ctx context.Context, rel string) error {
	res, err := c.edge(ctx, http.MethodDelete, "/files/"+rel, nil, 0, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return decode(res, nil)
}

func (c *Client) PutBlob(ctx context.Context, did, cid, local string) error {
	return c.putLocal(ctx, "/blobs/"+did+"/"+cid, local, nil)
}

// PutBlobFrom uploads a blob read from elsewhere, as from the PDS's bucket.
func (c *Client) PutBlobFrom(ctx context.Context, did, cid string, body io.Reader, size int64) error {
	return c.put(ctx, "/blobs/"+did+"/"+cid, body, size, nil)
}

func (c *Client) putLocal(ctx context.Context, path, local string, header map[string]string) error {
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	return c.put(ctx, path, f, info.Size(), header)
}

func (c *Client) put(ctx context.Context, path string, r io.Reader, size int64, header map[string]string) error {
	var body io.Reader = r
	counted := &countingReader{r: r, onRead: c.OnSent}
	if c.OnSent != nil {
		body = counted
	}
	res, err := c.edge(ctx, http.MethodPut, path, body, size, header)
	if err == nil {
		defer res.Body.Close()
		err = decode(res, nil)
	}
	if err != nil && c.OnSent != nil {
		c.OnSent(-counted.n)
	}
	return err
}

// countingReader reports every read, for upload progress.
type countingReader struct {
	r      io.Reader
	n      int64
	onRead func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.n += int64(n)
		c.onRead(int64(n))
	}
	return n, err
}

func (c *Client) edge(ctx context.Context, method, path string, body io.Reader, size int64, header map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.UploadURL, "/")+path, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the upload address could not be reached: %w", err)
	}
	return res, nil
}

func decode(res *http.Response, into any) error {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode/100 != 2 {
		var failure struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &failure) == nil && failure.Message != "" {
			return fmt.Errorf("%s (%d)", failure.Message, res.StatusCode)
		}
		return fmt.Errorf("answered %d", res.StatusCode)
	}
	if into == nil || len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, into)
}

// newHTTP is a client with no overall timeout, since a database file can
// take a long time to upload, and a bounded wait for each response.
func newHTTP() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 10 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   16,
	}}
}
