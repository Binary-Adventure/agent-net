package node_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Binary-Adventure/agent-net/internal/config"
	"github.com/Binary-Adventure/agent-net/internal/envelope"
	"github.com/Binary-Adventure/agent-net/internal/identity"
	"github.com/Binary-Adventure/agent-net/internal/inbox"
	"github.com/Binary-Adventure/agent-net/internal/localapi"
	"github.com/Binary-Adventure/agent-net/internal/node"
	"github.com/Binary-Adventure/agent-net/internal/testutil"
	"github.com/Binary-Adventure/agent-net/internal/xfer"
)

type transferEnv struct {
	a, b                 *node.Node
	cfgA, cfgB           *config.Config
	idA, idB             *identity.Identity
	shareA, shareB       string
	incomingA, incomingB string
}

func startTransferEnv(t *testing.T) *transferEnv {
	t.Helper()
	addrs := testutil.FreeAddrs(t, 4)
	rootA := t.TempDir()
	rootB := t.TempDir()
	e := &transferEnv{
		shareA:    filepath.Join(rootA, "share"),
		shareB:    filepath.Join(rootB, "share"),
		incomingA: filepath.Join(rootA, "incoming"),
		incomingB: filepath.Join(rootB, "incoming"),
	}
	if err := os.MkdirAll(e.shareA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.shareB, 0o755); err != nil {
		t.Fatal(err)
	}
	e.cfgA = &config.Config{
		Name:            "a",
		Listen:          addrs[0],
		LocalAPI:        addrs[1],
		DataDir:         filepath.Join(rootA, "data"),
		IncomingDir:     e.incomingA,
		ShareRoots:      []string{e.shareA},
		MaxDatasetBytes: 1 << 20,
		WaitMaxS:        120,
	}
	e.cfgB = &config.Config{
		Name:            "b",
		Listen:          addrs[2],
		LocalAPI:        addrs[3],
		DataDir:         filepath.Join(rootB, "data"),
		IncomingDir:     e.incomingB,
		ShareRoots:      []string{e.shareB},
		MaxDatasetBytes: 1 << 20,
		WaitMaxS:        120,
	}
	e.idA = testutil.InitIdentity(t, e.cfgA)
	e.idB = testutil.InitIdentity(t, e.cfgB)
	e.cfgA.Peers = []config.Peer{{Name: "b", ID: e.idB.ID, Addr: e.cfgB.Listen}}
	e.cfgB.Peers = []config.Peer{{Name: "a", ID: e.idA.ID, Addr: e.cfgA.Listen}}
	e.a = testutil.StartNode(t, e.cfgA)
	e.b = testutil.StartNode(t, e.cfgB)
	return e
}

func waitTransfer(t *testing.T, n *node.Node, id string) xfer.Status {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		sts := n.Transfers(id)
		if len(sts) > 0 {
			st := sts[0]
			if st.State == "done" || st.State == "failed" {
				return st
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("transfer %s did not finish", id)
	return xfer.Status{}
}

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestDatasetFileAndDirRoundTrip(t *testing.T) {
	e := startTransferEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Single file.
	fileContent := []byte("hello dataset\n")
	filePath := filepath.Join(e.shareA, "hello.txt")
	if err := os.WriteFile(filePath, fileContent, 0o644); err != nil {
		t.Fatal(err)
	}
	id, err := e.a.SendDataset(ctx, "b", filePath, "default", "thread-file", "note-file")
	if err != nil {
		t.Fatalf("SendDataset file: %v", err)
	}
	st := waitTransfer(t, e.a, id)
	if st.State != "done" || st.Error != "" {
		t.Fatalf("file transfer status = %+v", st)
	}
	if st.Direction != "out" || st.Peer != "b" || st.Total != int64(len(fileContent)) || st.Bytes != int64(len(fileContent)) {
		t.Fatalf("file transfer fields = %+v", st)
	}

	recs := e.b.ReceivedDatasets()
	if len(recs) != 1 {
		t.Fatalf("received datasets = %+v, want 1", recs)
	}
	rec := recs[0]
	if rec.Name != "hello.txt" || rec.SHA256 != shaHex(fileContent) || rec.From != e.idA.ID || rec.Note != "note-file" {
		t.Fatalf("received metadata = %+v", rec)
	}
	if got, err := os.ReadFile(rec.Path); err != nil || !bytes.Equal(got, fileContent) {
		t.Fatalf("received file = %q, %v; want %q", got, err, fileContent)
	}
	if !strings.HasPrefix(rec.Path, e.incomingB) {
		t.Fatalf("received path %s outside incoming dir %s", rec.Path, e.incomingB)
	}
	msgs, err := e.b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "default", Thread: "thread-file", Max: 10, Timeout: 100 * time.Millisecond})
	if err != nil || len(msgs) != 1 {
		t.Fatalf("dataset inbox wait = %v, %v", msgs, err)
	}
	dm := msgs[0]
	if dm.Kind != "dataset" || dm.Thread != "thread-file" || dm.Dataset == nil || dm.Dataset.Path != rec.Path || dm.Dataset.SHA256 != rec.SHA256 || dm.Dataset.Note != "note-file" || dm.Dataset.Size != rec.Size {
		t.Fatalf("dataset inbox message = %+v (dataset=%+v)", dm, dm.Dataset)
	}
	if _, err := e.b.Inbox().Ack([]string{dm.ID}); err != nil {
		t.Fatal(err)
	}

	// Directory packed as deterministic tar and extracted.
	dirSrc := filepath.Join(e.shareA, "set")
	if err := os.MkdirAll(filepath.Join(dirSrc, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"one.txt": "first", "sub/two.bin": "second-data"}
	for rel, body := range files {
		if err := os.WriteFile(filepath.Join(dirSrc, filepath.FromSlash(rel)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	id2, err := e.a.SendDataset(ctx, "b", dirSrc, "data", "", "note-dir")
	if err != nil {
		t.Fatalf("SendDataset dir: %v", err)
	}
	st2 := waitTransfer(t, e.a, id2)
	if st2.State != "done" {
		t.Fatalf("dir transfer status = %+v", st2)
	}
	recs = e.b.ReceivedDatasets()
	if len(recs) != 2 {
		t.Fatalf("received datasets = %d, want 2: %+v", len(recs), recs)
	}
	var dirRec xfer.ReceivedDataset
	for _, r := range recs {
		if r.Name == "set" {
			dirRec = r
		}
	}
	if dirRec.Path == "" {
		t.Fatalf("no dir dataset in %+v", recs)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(dirRec.Path, filepath.FromSlash(rel)))
		if err != nil || string(got) != want {
			t.Fatalf("extracted %s = %q, %v; want %q", rel, got, err, want)
		}
	}
	msgs, err = e.b.Inbox().Wait(ctx, inbox.WaitOpts{Mailbox: "data", Max: 10, Timeout: 100 * time.Millisecond})
	if err != nil || len(msgs) != 1 || msgs[0].Kind != "dataset" || msgs[0].Dataset == nil || msgs[0].Dataset.Path != dirRec.Path {
		t.Fatalf("dir dataset inbox = %+v, %v", msgs, err)
	}

	// Tools through the local API: dataset_list on B, transfer_status on A.
	tokenB, err := localapi.LoadToken(e.cfgB.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	clientB := localapi.NewClient("http://"+e.b.LocalAPIAddr(), tokenB)
	raw, err := clientB.Call(ctx, "dataset_list", nil)
	if err != nil {
		t.Fatalf("dataset_list: %v", err)
	}
	var listed []xfer.ReceivedDataset
	if err := json.Unmarshal(raw, &listed); err != nil || len(listed) != 2 {
		t.Fatalf("dataset_list = %s, %v", raw, err)
	}

	tokenA, err := localapi.LoadToken(e.cfgA.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	clientA := localapi.NewClient("http://"+e.a.LocalAPIAddr(), tokenA)
	raw, err = clientA.Call(ctx, "transfer_status", map[string]string{"transfer_id": id})
	if err != nil {
		t.Fatalf("transfer_status: %v", err)
	}
	var statuses []xfer.Status
	if err := json.Unmarshal(raw, &statuses); err != nil || len(statuses) != 1 || statuses[0].State != "done" {
		t.Fatalf("transfer_status = %s, %v", raw, err)
	}

	// dataset_send through the local API.
	toolPath := filepath.Join(e.shareA, "via-tool.txt")
	if err := os.WriteFile(toolPath, []byte("via tool"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err = clientA.Call(ctx, "dataset_send", map[string]string{"to": "b", "path": toolPath, "mailbox": "tools"})
	if err != nil {
		t.Fatalf("dataset_send tool: %v", err)
	}
	var sent struct {
		TransferID string `json:"transfer_id"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil || sent.TransferID == "" {
		t.Fatalf("dataset_send result = %s, %v", raw, err)
	}
	if st := waitTransfer(t, e.a, sent.TransferID); st.State != "done" {
		t.Fatalf("tool transfer status = %+v", st)
	}
}

func TestDatasetOutsideShareRootsRejected(t *testing.T) {
	e := startTransferEnv(t)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, err := e.a.SendDataset(ctx, "b", outside, "default", "", "")
	if !errors.Is(err, envelope.ErrUnauthorized) {
		t.Fatalf("outside share_roots err = %v, want ErrUnauthorized", err)
	}
}

func TestChecksumMismatchAndOversizeOffer(t *testing.T) {
	e := startTransferEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	data := []byte("this content will not match the offered hash")
	wrongSHA := shaHex([]byte("other content"))
	tid := xfer.TransferID(wrongSHA, e.idB.ID, "bad.bin")
	offer := xfer.Offer{Tid: tid, Name: "bad.bin", Kind: "file", Size: int64(len(data)), SHA256: wrongSHA, Mailbox: "default"}
	raw, err := e.a.Request(ctx, "b", "xfer.offer", offer)
	if err != nil {
		t.Fatalf("offer: %v", err)
	}
	var reply xfer.OfferReply
	if err := json.Unmarshal(raw, &reply); err != nil || !reply.Accept || reply.Offset != 0 {
		t.Fatalf("offer reply = %s, %v", raw, err)
	}
	peerB, ok := e.cfgA.Resolve("b")
	if !ok {
		t.Fatal("peer b missing")
	}
	err = e.a.TransferPut(ctx, peerB, tid, 0, int64(len(data)), bytes.NewReader(data))
	if !errors.Is(err, envelope.ErrChecksumMismatch) {
		t.Fatalf("PUT with wrong content err = %v, want checksum_mismatch", err)
	}
	if _, statErr := os.Stat(filepath.Join(e.incomingB, ".partial", tid)); !os.IsNotExist(statErr) {
		t.Fatalf("partial file still exists after checksum mismatch: %v", statErr)
	}
	if recs := e.b.ReceivedDatasets(); len(recs) != 0 {
		t.Fatalf("received datasets after mismatch = %+v", recs)
	}

	// Oversize offer is rejected with too_large.
	big := xfer.Offer{
		Tid:    envelope.NewID(),
		Name:   "big.bin",
		Kind:   "file",
		Size:   e.cfgB.MaxDatasetBytes + 1,
		SHA256: shaHex(data),
	}
	_, err = e.a.Request(ctx, "b", "xfer.offer", big)
	if !errors.Is(err, envelope.ErrTooLarge) {
		t.Fatalf("oversize offer err = %v, want ErrTooLarge", err)
	}
}

func TestDatasetPutResumeAfterCut(t *testing.T) {
	e := startTransferEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	content := bytes.Repeat([]byte("0123456789abcdef"), 4000) // 64 KiB
	sha := shaHex(content)
	tid := xfer.TransferID(sha, e.idB.ID, "resume.bin")
	offer := xfer.Offer{Tid: tid, Name: "resume.bin", Kind: "file", Size: int64(len(content)), SHA256: sha, Mailbox: "default", Note: "resume"}
	raw, err := e.a.Request(ctx, "b", "xfer.offer", offer)
	if err != nil {
		t.Fatalf("initial offer: %v", err)
	}
	var reply xfer.OfferReply
	if err := json.Unmarshal(raw, &reply); err != nil || !reply.Accept || reply.Offset != 0 {
		t.Fatalf("initial offer reply = %s, %v", raw, err)
	}

	half := len(content) / 2
	tr := &http.Transport{TLSClientConfig: identity.ClientTLS(e.idA, e.idB.ID)}
	hc := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://"+e.b.Addr()+"/v1/xfer/"+tid, bytes.NewReader(content[:half]))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(content)) // promise full body, send only half then EOF
	req.Header.Set("X-Offset", "0")
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := hc.Do(req)
	if err == nil {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("truncated PUT unexpectedly succeeded: %s", body)
		}
	}
	// Wait for the server to persist the received prefix.
	partial := filepath.Join(e.incomingB, ".partial", tid)
	deadline := time.Now().Add(2 * time.Second)
	for {
		info, statErr := os.Stat(partial)
		if statErr == nil && info.Size() == int64(half) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("partial size = %v (err %v), want %d", infoSize(info), statErr, half)
		}
		time.Sleep(10 * time.Millisecond)
	}

	raw, err = e.a.Request(ctx, "b", "xfer.offer", offer)
	if err != nil {
		t.Fatalf("resume offer: %v", err)
	}
	if err := json.Unmarshal(raw, &reply); err != nil || !reply.Accept || reply.Offset != int64(half) {
		t.Fatalf("resume offer reply = %s, want offset %d", raw, half)
	}
	peerB, _ := e.cfgA.Resolve("b")
	if err := e.a.TransferPut(ctx, peerB, tid, int64(half), int64(len(content)), bytes.NewReader(content[half:])); err != nil {
		t.Fatalf("resume PUT: %v", err)
	}
	recs := e.b.ReceivedDatasets()
	if len(recs) != 1 || recs[0].Name != "resume.bin" {
		t.Fatalf("received after resume = %+v", recs)
	}
	got, err := os.ReadFile(recs[0].Path)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("resumed file mismatch: err=%v len=%d want %d", err, len(got), len(content))
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial still exists after resume: %v", err)
	}
}

func infoSize(info os.FileInfo) int64 {
	if info == nil {
		return -1
	}
	return info.Size()
}

func buildBadTar(t *testing.T, name string, typeflag byte, body, linkname string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := &tar.Header{Name: name, Typeflag: typeflag, Mode: 0o644, Size: int64(len(body)), Linkname: linkname}
	if typeflag == tar.TypeSymlink || typeflag == tar.TypeLink {
		hdr.Size = 0
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if typeflag == tar.TypeReg && len(body) > 0 {
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUnsafeTarRejected(t *testing.T) {
	e := startTransferEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	peerB, _ := e.cfgA.Resolve("b")
	cases := []struct {
		name     string
		entry    string
		typeflag byte
		body     string
		linkname string
	}{
		{"dotdot", "../escape-dotdot.txt", tar.TypeReg, "evil", ""},
		{"absolute", "/abs-escape.txt", tar.TypeReg, "evil", ""},
		{"symlink", "link", tar.TypeSymlink, "", "../outside"},
		{"hardlink", "hard", tar.TypeLink, "", "a.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tarBytes := buildBadTar(t, tc.entry, tc.typeflag, tc.body, tc.linkname)
			sha := shaHex(tarBytes)
			tid := xfer.TransferID(sha, e.idB.ID, "bad-"+tc.name)
			offer := xfer.Offer{Tid: tid, Name: "bad-" + tc.name, Kind: "tar", Size: int64(len(tarBytes)), SHA256: sha, Mailbox: "default"}
			raw, err := e.a.Request(ctx, "b", "xfer.offer", offer)
			if err != nil {
				t.Fatalf("offer: %v", err)
			}
			var reply xfer.OfferReply
			if err := json.Unmarshal(raw, &reply); err != nil || !reply.Accept {
				t.Fatalf("offer reply = %s, %v", raw, err)
			}
			err = e.a.TransferPut(ctx, peerB, tid, 0, int64(len(tarBytes)), bytes.NewReader(tarBytes))
			if !errors.Is(err, envelope.ErrBadRequest) {
				t.Fatalf("unsafe tar PUT err = %v, want bad_request", err)
			}
			for _, escaped := range []string{
				filepath.Join(e.incomingB, "escape-dotdot.txt"),
				filepath.Join(e.incomingB, ".partial", "escape-dotdot.txt"),
				filepath.Join(e.incomingB, "abs-escape.txt"),
				filepath.Join(e.incomingB, ".partial", "abs-escape.txt"),
				filepath.Join(e.incomingB, "b", "abs-escape.txt"),
			} {
				if _, err := os.Lstat(escaped); !os.IsNotExist(err) {
					t.Fatalf("unsafe tar created %s (err=%v)", escaped, err)
				}
			}
			if recs := e.b.ReceivedDatasets(); len(recs) != 0 {
				t.Fatalf("unsafe tar was recorded as received: %+v", recs)
			}
		})
	}
}
