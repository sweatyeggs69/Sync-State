package syncstate

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

// Store is the plugin's private key/value state. The host keeps it
// encrypted at rest and never exposes it.
type Store interface {
	Read(ctx context.Context, key string) ([]byte, bool, error)
	Write(ctx context.Context, key string, value []byte) error
}

// HostStore keeps state in the host's per-installation instance state.
type HostStore struct{}

func (HostStore) Read(ctx context.Context, key string) ([]byte, bool, error) {
	host := runtime.Host()
	if host == nil {
		return nil, false, errors.New("plugin host is not connected")
	}
	return host.ReadInstanceState(ctx, key)
}

func (HostStore) Write(ctx context.Context, key string, value []byte) error {
	host := runtime.Host()
	if host == nil {
		return errors.New("plugin host is not connected")
	}
	return host.WriteInstanceState(ctx, key, value)
}

// MemoryStore is an in-process Store for tests.
type MemoryStore struct {
	mu     sync.Mutex
	values map[string][]byte
}

func (m *MemoryStore) Read(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[key]
	return append([]byte(nil), value...), ok, nil
}

func (m *MemoryStore) Write(_ context.Context, key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values == nil {
		m.values = map[string][]byte{}
	}
	m.values[key] = append([]byte(nil), value...)
	return nil
}

// Snapshot is what each endpoint looked like for one person after the last
// run: endpoint name -> Ref -> record.
type Snapshot struct {
	TakenAt   time.Time                    `json:"at"`
	Endpoints map[string]map[string]Record `json:"ep"`
}

// The host allows 256 KiB per value and 256 keys per plugin, so snapshots
// are gzipped and split into chunks well under the value limit. Each person
// uses one pointer key plus chunks in two alternating slots.
const snapshotChunk = 200 << 10

func snapshotKey(person string) string {
	sum := sha256.Sum256([]byte(person))
	return "snap:" + hex.EncodeToString(sum[:8])
}

func loadSnapshot(ctx context.Context, store Store, person string) (*Snapshot, error) {
	base := snapshotKey(person)
	meta, found, err := store.Read(ctx, base)
	if err != nil || !found || len(meta) == 0 {
		return nil, err
	}
	slot, count, _ := strings.Cut(string(meta), ":")
	chunks, err := strconv.Atoi(count)
	if err != nil || chunks <= 0 || (slot != "a" && slot != "b") {
		return nil, nil
	}
	var packed bytes.Buffer
	for i := 0; i < chunks; i++ {
		part, found, err := store.Read(ctx, base+":"+slot+strconv.Itoa(i))
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("snapshot for %s is incomplete", person)
		}
		packed.Write(part)
	}
	reader, err := gzip.NewReader(&packed)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	snap := &Snapshot{}
	if err := json.Unmarshal(raw, snap); err != nil {
		return nil, err
	}
	return snap, nil
}

func saveSnapshot(ctx context.Context, store Store, person string, snap *Snapshot) error {
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	if _, err := writer.Write(raw); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	data := packed.Bytes()
	base := snapshotKey(person)
	// Write into the slot not in use, then switch the pointer, so a save
	// that fails part-way leaves the previous snapshot readable.
	slot := "a"
	if meta, found, err := store.Read(ctx, base); err == nil && found && strings.HasPrefix(string(meta), "a:") {
		slot = "b"
	}
	chunks := 0
	for start := 0; start < len(data) || chunks == 0; start += snapshotChunk {
		end := min(start+snapshotChunk, len(data))
		if err := store.Write(ctx, base+":"+slot+strconv.Itoa(chunks), data[start:end]); err != nil {
			return err
		}
		chunks++
	}
	return store.Write(ctx, base, []byte(slot+":"+strconv.Itoa(chunks)))
}
