package stellarjay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// KeyMigrationInfo describes an offline migration to a new data key. Node
// hashes necessarily change because the ciphertext is content-addressed.
type KeyMigrationInfo struct {
	SourceRoot      string            `json:"source_root"`
	DestinationRoot string            `json:"destination_root"`
	Nodes           int               `json:"nodes"`
	NamedRefs       int               `json:"named_refs"`
	HashMap         map[string]string `json:"hash_map"`
}

// MigrateDataKey decrypts the complete source history and writes an equivalent
// history to a new, previously nonexistent directory using newEncodedKey. The
// supersedes and retracts fields of a payload are rewritten to the new hash of
// the event they name, so corrections and undos keep their effect; everything
// else in a payload is copied as it is.
//
// The source is held read-only for the duration. Callers must keep the service
// offline so the returned destination is a complete cutover point. If only the
// final destination close fails, the completed destination is preserved and the
// populated result is returned alongside the error for operator verification.
func (s *Store) MigrateDataKey(destinationDir, newEncodedKey string) (result KeyMigrationInfo, returnErr error) {
	return s.migrateDataKey(destinationDir, newEncodedKey, OpenStoreWithDataKey)
}

func (s *Store) migrateDataKey(
	destinationDir, newEncodedKey string,
	openDestination func(string, string) (*Store, error),
) (result KeyMigrationInfo, returnErr error) {
	sourceAbs, err := filepath.Abs(s.dir)
	if err != nil {
		return KeyMigrationInfo{}, err
	}
	destinationAbs, err := filepath.Abs(strings.TrimSpace(destinationDir))
	if err != nil {
		return KeyMigrationInfo{}, err
	}
	if destinationAbs == sourceAbs {
		return KeyMigrationInfo{}, appErr(ErrValidation, "destination must differ from the source store")
	}
	if _, err := os.Lstat(destinationAbs); err == nil {
		return KeyMigrationInfo{}, appErr(ErrConflict, "destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return KeyMigrationInfo{}, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	sourceRoot, err := s.currentRoot()
	if err != nil {
		return KeyMigrationInfo{}, err
	}
	if sourceRoot != s.indexedRoot() {
		return KeyMigrationInfo{}, appErr(ErrIntegrity, "current root does not match the in-memory history index")
	}

	if err := os.MkdirAll(filepath.Dir(destinationAbs), 0o700); err != nil {
		return KeyMigrationInfo{}, err
	}
	if err := os.Mkdir(destinationAbs, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return KeyMigrationInfo{}, appErr(ErrConflict, "destination already exists")
		}
		return KeyMigrationInfo{}, err
	}
	cleanupDestination := true
	var destination *Store
	destinationOpen := false
	defer func() {
		if destinationOpen {
			if err := destination.Close(); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("close incomplete destination: %w", err))
			}
		}
		if cleanupDestination {
			if err := os.RemoveAll(destinationAbs); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("remove incomplete destination %s: %w", destinationAbs, err))
			}
		}
	}()

	destination, err = openDestination(destinationAbs, newEncodedKey)
	if err != nil {
		return KeyMigrationInfo{}, fmt.Errorf("open destination store: %w", err)
	}
	destinationOpen = true

	rootMap := make(map[string]string, len(s.history))
	newRoot := ""
	for _, hash := range s.history {
		node, err := s.readNode(hash)
		if err != nil {
			return KeyMigrationInfo{}, err
		}
		if isEraseRecord(node) {
			record, err := s.decodeEraseRecord(node)
			if err != nil {
				return KeyMigrationInfo{}, err
			}
			newHash, err := destination.migrateEraseRecord(record, node, rootMap)
			if err != nil {
				return KeyMigrationInfo{}, err
			}
			rootMap[hash] = newHash
			newRoot = newHash
			continue
		}
		// An erased event is copied with the payload null, and its erase record
		// blanks it again.
		payload, err := s.nodePayload(node)
		if err != nil {
			return KeyMigrationInfo{}, err
		}
		payload, err = translateReferences(payload, rootMap)
		if err != nil {
			return KeyMigrationInfo{}, appErr(ErrIntegrity, "payload of event %s: %v", hash, err)
		}
		// The destination seals each request hash again under the new key, so
		// neither an unkeyed hash nor one sealed under the old key is copied.
		newHash, err := destination.appendMigrated(Context{Actor: node.Actor, Role: node.Role}, AppendOptions{
			Type: node.Type, EntityID: node.EntityID, Command: node.Command,
			Payload: json.RawMessage(payload), CreatedAt: node.CreatedAt,
			RequestID: node.RequestID, RequestHash: node.RequestHash,
		}, newRoot)
		if err != nil {
			return KeyMigrationInfo{}, err
		}
		rootMap[hash] = newHash
		newRoot = newHash
	}

	refs, err := os.ReadDir(filepath.Join(s.dir, "refs", "named"))
	if err != nil {
		return KeyMigrationInfo{}, err
	}
	namedRefs := 0
	for _, entry := range refs {
		if !entry.Type().IsRegular() {
			return KeyMigrationInfo{}, appErr(ErrIntegrity, "named ref %q is not a regular file", entry.Name())
		}
		raw, err := os.ReadFile(filepath.Join(s.dir, "refs", "named", entry.Name()))
		if err != nil {
			return KeyMigrationInfo{}, err
		}
		mapped, ok := rootMap[strings.TrimSpace(string(raw))]
		if !ok {
			return KeyMigrationInfo{}, appErr(ErrIntegrity, "named ref %q points outside the current history", entry.Name())
		}
		if err := destination.WriteNamedRefAt(entry.Name(), mapped, ""); err != nil {
			return KeyMigrationInfo{}, err
		}
		namedRefs++
	}

	result = KeyMigrationInfo{
		SourceRoot: sourceRoot, DestinationRoot: newRoot,
		Nodes: len(s.history), NamedRefs: namedRefs, HashMap: rootMap,
	}
	cleanupDestination = false
	if err := destination.Close(); err != nil {
		destinationOpen = false
		return result, fmt.Errorf("close completed destination store %s: %w", destinationAbs, err)
	}
	destinationOpen = false
	return result, nil
}

// translateReferences replaces the hash in a payload's top-level supersedes and
// retracts fields with that event's hash in the new store. Fields are matched
// the way package facts decodes them, ignoring case and allowing repeats. A
// value that names no migrated event is left alone, and every other byte is
// kept, so key order and number precision survive.
func translateReferences(payload []byte, hashes map[string]string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	if tok, err := dec.Token(); err != nil {
		return nil, err
	} else if tok != json.Delim('{') {
		return payload, nil
	}
	var out []byte
	copied := 0
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		name, _ := key.(string)
		if !strings.EqualFold(name, "supersedes") && !strings.EqualFold(name, "retracts") {
			continue
		}
		var old string
		if json.Unmarshal(value, &old) != nil || hashes[old] == "" {
			continue
		}
		end := int(dec.InputOffset())
		out = append(out, payload[copied:end-len(value)]...)
		out = append(out, '"')
		out = append(out, hashes[old]...)
		out = append(out, '"')
		copied = end
	}
	return append(out, payload[copied:]...), nil
}
