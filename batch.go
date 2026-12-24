package stellarjay

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// batchWriters is how many event files a batch writes at once. Each file is
// synced to disk, and the disk can take many syncs together.
const batchWriters = 16

// AppendBatchAt appends events in order, all or none, only when expectedRoot is
// still the current root. It returns one hash for each event. Each event is
// stored on its own, so it can be corrected, undone or erased like any other.
//
// Every event is on disk before the root moves to the last one, so neither a
// reader nor a crash ever sees part of a batch. An event refused by the store
// refuses the whole batch and nothing is written. An empty batch writes nothing.
//
// Other calls on the store wait while a batch is written, and the batch is held
// in memory, so split a very large import into several batches.
func (s *Store) AppendBatchAt(ctx Context, events []AppendOptions, expectedRoot string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, err := s.rootForAppend(&expectedRoot)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return []string{}, nil
	}

	nodes := make([]Node, len(events))
	files := make([][]byte, len(events))
	hashes := make([]string, len(events))
	requests := make(map[string]bool)
	parent := root
	for i, event := range events {
		if err := s.checkWritable(event); err != nil {
			return nil, inBatch(i, err)
		}
		if event.RequestID != "" {
			if requests[event.RequestID] {
				return nil, inBatch(i, appErr(ErrConflict, "request ID is used twice in this batch"))
			}
			requests[event.RequestID] = true
		}
		nodes[i], files[i], err = s.prepareNode(ctx, event, parent)
		if err != nil {
			return nil, inBatch(i, err)
		}
		hashes[i] = nodes[i].Hash
		parent = nodes[i].Hash
	}

	if err := s.writeBatchFiles(hashes, files); err != nil {
		return nil, errors.Join(err, s.removeBatchFiles(hashes))
	}
	if err := atomicWriteFile(s.rootPath(), []byte(parent+"\n"), 0o600); err != nil {
		// The root may have moved before the error. Its events must then stay.
		if current, readErr := s.currentRoot(); readErr == nil && current == root {
			err = errors.Join(err, s.removeBatchFiles(hashes))
		}
		return nil, err
	}
	for _, node := range nodes {
		s.indexNode(node)
	}
	return hashes, nil
}

// inBatch says which event of a batch an error is about, and keeps its code.
func inBatch(i int, err error) error {
	var coded *AppError
	if errors.As(err, &coded) {
		return appErr(coded.Code, "event %d of the batch: %s", i+1, coded.Message)
	}
	return fmt.Errorf("event %d of the batch: %w", i+1, err)
}

// writeBatchFiles writes and syncs the event files, then their directory. The
// files go straight to their final names, because nothing refers to them until
// the root moves.
func (s *Store) writeBatchFiles(hashes []string, files [][]byte) error {
	next := make(chan int)
	stop := make(chan struct{})
	var once sync.Once
	var failure error
	var writers sync.WaitGroup
	for range min(batchWriters, len(files)) {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := range next {
				if err := createSynced(s.NodePath(hashes[i]), files[i]); err != nil {
					once.Do(func() {
						failure = err
						close(stop)
					})
					return
				}
			}
		}()
	}
feed:
	for i := range files {
		select {
		case next <- i:
		case <-stop:
			break feed
		}
	}
	close(next)
	writers.Wait()
	if failure != nil {
		return failure
	}
	return syncDir(filepath.Join(s.dir, "objects", "nodes"))
}

// removeBatchFiles clears the files of a batch the root never reached. Files a
// crash leaves behind are outside the history, and the next erasure removes them.
func (s *Store) removeBatchFiles(hashes []string) error {
	var failures []error
	for _, hash := range hashes {
		if err := os.Remove(s.NodePath(hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func createSynced(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}
