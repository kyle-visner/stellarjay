package stellarjay

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const plainRequestHash = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func appendWithRequest(t *testing.T, store *Store, requestID, requestHash string) (string, bool, error) {
	t.Helper()
	root, err := store.CurrentRoot()
	if err != nil {
		t.Fatal(err)
	}
	return store.AppendIdempotent(Context{Actor: "agent", Role: "writer"}, AppendOptions{
		Type: "fact", Command: "remember", Payload: map[string]string{"phone": "555-0100"},
	}, root, requestID, requestHash)
}

func requireConflict(t *testing.T, err error) {
	t.Helper()
	var appErr *AppError
	if !errors.As(err, &appErr) || appErr.Code != ErrConflict {
		t.Fatalf("expected conflict, got %v", err)
	}
}

func TestRequestHashIsSealedOnDiskAndStillReplays(t *testing.T) {
	dir := t.TempDir()
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	store, err := OpenStoreWithDataKey(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	first, _, err := appendWithRequest(t, store, "request-1", plainRequestHash)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := appendWithRequest(t, store, "request-2", plainRequestHash)
	if err != nil {
		t.Fatal(err)
	}
	var sealed []string
	for _, hash := range []string{first, second} {
		raw, err := os.ReadFile(store.NodePath(hash))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), strings.TrimPrefix(plainRequestHash, "sha256:")) {
			t.Fatalf("unkeyed request hash is on disk: %s", raw)
		}
		var node Node
		if err := json.Unmarshal(raw, &node); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(node.RequestHash, sealedRequestHashPrefix) {
			t.Fatalf("request hash is not sealed: %q", node.RequestHash)
		}
		sealed = append(sealed, node.RequestHash)
	}
	if sealed[0] == sealed[1] {
		t.Fatal("equal contents in two requests share a stored hash")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenStoreWithDataKey(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hash, replayed, err := appendWithRequest(t, store, "request-1", plainRequestHash)
	if err != nil || !replayed || hash != first {
		t.Fatalf("retry after reopen: hash=%s replayed=%v err=%v", hash, replayed, err)
	}
	_, _, err = appendWithRequest(t, store, "request-1", "sha256:different")
	requireConflict(t, err)
	// The stored value is not itself accepted as a request hash.
	_, _, err = appendWithRequest(t, store, "request-1", sealed[0])
	requireConflict(t, err)
}

// testdata/unkeyed-store was written by the code before request hashes were
// sealed: one event with request ID "request-1" and plainRequestHash.
func TestStoreWithUnkeyedRequestHashStillReplaysAndMigrates(t *testing.T) {
	dir := t.TempDir()
	const root = "sha256:3812890127a34772b621a7b579ac5919ea358ed2d0b2c02c831fec45f03d1f40"
	name := strings.TrimPrefix(root, "sha256:") + ".json"
	raw, err := os.ReadFile(filepath.Join("testdata", "unkeyed-store", name))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), plainRequestHash) {
		t.Fatal("fixture does not hold an unkeyed request hash")
	}
	for path, data := range map[string][]byte{
		filepath.Join("objects", "nodes", name): raw,
		filepath.Join("refs", "root"):           []byte(root + "\n"),
	} {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	newKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("n", 32)))
	store, err := OpenStoreWithDataKey(dir, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, _, err := store.VerifyAll(); err != nil {
		t.Fatal(err)
	}
	hash, replayed, err := appendWithRequest(t, store, "request-1", plainRequestHash)
	if err != nil || !replayed || hash != root {
		t.Fatalf("retry of an unkeyed event: hash=%s replayed=%v err=%v", hash, replayed, err)
	}
	_, _, err = appendWithRequest(t, store, "request-1", "sha256:different")
	requireConflict(t, err)

	migratedDir := filepath.Join(t.TempDir(), "migrated")
	info, err := store.MigrateDataKey(migratedDir, newKey)
	if err != nil {
		t.Fatal(err)
	}
	migrated, err := OpenStoreWithDataKey(migratedDir, newKey)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	node, err := migrated.readNode(info.DestinationRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(node.RequestHash, sealedRequestHashPrefix) {
		t.Fatalf("migration kept an unkeyed request hash: %q", node.RequestHash)
	}
}
