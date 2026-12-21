package artifactversions

import (
	"cmp"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionartifacts"
)

// The live observer normally refreshes these every 30s. Bound the age even
// if a poll stalls, and leave small directories on the immediate read path.
const (
	inventoryTTL      = 45 * time.Second
	minInventoryFiles = 128
	maxInventoryFiles = 100_000
)

type fileInventory struct {
	dir              string
	root             os.FileInfo
	created, scanned time.Time
	files            []domain.SessionArtifactFile
}

type listInventory struct {
	mu       sync.Mutex
	entries  map[domain.SessionID]fileInventory
	files    int
	revision uint64
}

// ArtifactRevision fences scans against writes that race the artifact row read.
func (c *Capturer) ArtifactRevision() uint64 {
	c.inventory.mu.Lock()
	defer c.inventory.mu.Unlock()
	return c.inventory.revision
}

// InvalidateArtifacts prevents the next list from reusing an older scan.
func (c *Capturer) InvalidateArtifacts(id domain.SessionID) {
	inv := &c.inventory
	inv.mu.Lock()
	defer inv.mu.Unlock()
	inv.revision++
	inv.remove(id)
}

func (inv *listInventory) remove(id domain.SessionID) {
	inv.files -= len(inv.entries[id].files)
	delete(inv.entries, id)
}

// RecentArtifacts returns a private copy for a board read. Never use it for
// file access, versioning, single-session reads or output type repairs.
func (c *Capturer) RecentArtifacts(sess domain.SessionRecord) []domain.SessionArtifactFile {
	if sess.IsTerminated || !sess.OutputType.HasArtifact() {
		return nil
	}
	inv := &c.inventory
	inv.mu.Lock()
	entry, ok := inv.entries[sess.ID]
	inv.mu.Unlock()
	if !ok || entry.dir != cmp.Or(sess.Metadata.ArtifactDir, sessionartifacts.Dir(c.dataDir, sess.ID)) ||
		!entry.created.Equal(sess.CreatedAt) || c.now().Sub(entry.scanned) >= inventoryTTL {
		return nil
	}
	root, err := os.Lstat(entry.dir)
	if err != nil || !os.SameFile(entry.root, root) || !entry.root.ModTime().Equal(root.ModTime()) {
		return nil
	}
	return cloneFiles(entry.files)
}

func cloneFiles(files []domain.SessionArtifactFile) []domain.SessionArtifactFile {
	out := slices.Clone(files)
	for i := range out {
		out[i].PreviousPaths = slices.Clone(out[i].PreviousPaths)
	}
	return out
}

// trackMu serializes publishers. Never hold the inventory lock for disk I/O.
func (c *Capturer) remember(sess domain.SessionRecord, entry fileInventory, revision uint64) {
	inv := &c.inventory
	inv.mu.Lock()
	defer inv.mu.Unlock()
	inv.remove(sess.ID)
	if revision != inv.revision || sess.IsTerminated || entry.root == nil || !entry.root.IsDir() ||
		len(entry.files) < minInventoryFiles || len(entry.files) > maxInventoryFiles {
		return
	}
	if inv.entries == nil {
		inv.entries = make(map[domain.SessionID]fileInventory)
	}
	for id, other := range inv.entries {
		if entry.scanned.Sub(other.scanned) >= inventoryTTL || inv.files+len(entry.files) > maxInventoryFiles {
			inv.remove(id)
		}
	}
	entry.files = cloneFiles(entry.files)
	inv.entries[sess.ID] = entry
	inv.files += len(entry.files)
}
