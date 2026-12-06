package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
)

const inventoryDirectoryBatch = 128

// Keep a small stack on the heap. Overflow records end with their length so
// they can be popped (and the space reused) without an in-memory offset index.
type inventoryWorklist struct {
	keys      []string
	spill     *os.File
	namedPath string
	end       int64
}

func (w *inventoryWorklist) push(key string) error {
	if w.end == 0 && len(w.keys) < inventoryDirectoryBatch {
		w.keys = append(w.keys, key)
		return nil
	}
	if w.spill == nil {
		// The reserved probe prefix also excludes this file from concurrent
		// listings if the configured temporary directory is on the managed volume.
		file, err := os.CreateTemp("", readinessProbePrefix+"inventory-*")
		if err != nil {
			return err
		}
		w.spill = file
		w.namedPath = file.Name()
		if runtime.GOOS != "windows" {
			if err := os.Remove(file.Name()); err != nil {
				return err
			}
			w.namedPath = ""
		}
	}
	record := binary.LittleEndian.AppendUint32([]byte(key), uint32(len(key)))
	if _, err := w.spill.WriteAt(record, w.end); err != nil {
		return err
	}
	w.end += int64(len(record))
	return nil
}

func (w *inventoryWorklist) pop() (string, error) {
	if w.end > 0 {
		var trailer [4]byte
		if _, err := w.spill.ReadAt(trailer[:], w.end-4); err != nil {
			return "", err
		}
		size := int64(binary.LittleEndian.Uint32(trailer[:]))
		start := w.end - 4 - size
		if start < 0 || size == 0 {
			return "", fmt.Errorf("invalid inventory worklist record")
		}
		key := make([]byte, size)
		if _, err := w.spill.ReadAt(key, start); err != nil {
			return "", err
		}
		w.end = start
		return string(key), nil
	}
	if len(w.keys) == 0 {
		return "", nil
	}
	last := len(w.keys) - 1
	key := w.keys[last]
	w.keys[last] = ""
	w.keys = w.keys[:last]
	return key, nil
}

func (w *inventoryWorklist) close() error {
	if w.spill == nil {
		return nil
	}
	err := w.spill.Close()
	if w.namedPath != "" {
		err = errors.Join(err, os.Remove(w.namedPath))
	}
	return err
}
