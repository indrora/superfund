package functl

import (
	"fmt"

	"github.com/indrora/superfund/internal/events"
	"github.com/indrora/superfund/internal/search"
	"github.com/spf13/cobra"
)

// Indexer is the part of the search service functl uses.
type Indexer interface {
	// Reindex queues a forced index run; "" means every repo.
	Reindex(name string) error
	// QueueDepth reports debouncing, queued and running index runs.
	QueueDepth() (pending, queued, running int)
	// IndexStatus reports a repo's last index run and queue position.
	IndexStatus(name string) search.IndexStatus
}

// indexCell describes a repo's search index for a table cell: the queue
// position while a run is pending or running, else when it last indexed.
func indexCell(b *Backend, name string) string {
	if b.Search == nil {
		return "off"
	}
	st := b.Search.IndexStatus(name)
	switch {
	case st.Queue != search.QueueIdle:
		return st.Queue
	case !st.Indexed:
		return "never"
	case st.Last.Error != "":
		return fmtTime(st.Last.IndexedAt) + " (failed)"
	}
	return fmtTime(st.Last.IndexedAt)
}

// reindex: functl reindex [repo]
func reindex(c *call) error {
	pos := c.args
	if c.b.Search == nil {
		return fmt.Errorf("search is not available")
	}
	if len(pos) == 1 {
		m, err := c.liveRepo(pos[0])
		if err != nil {
			return err
		}
		if err := c.b.Search.Reindex(m.Name); err != nil {
			return err
		}
		c.publish(events.TypeAdminReindex, m.Name, nil)
		c.printf("queued %s for reindexing\n", m.Name)
		return nil
	}
	if err := c.b.Search.Reindex(""); err != nil {
		return err
	}
	c.publish(events.TypeAdminReindex, "", events.ChangeData{Note: "all repositories"})
	c.printf("queued every repository for reindexing\n")
	return nil
}

// searchStatus is the status line for search.
func searchStatus(b *Backend) string {
	if b.Search == nil {
		return "off"
	}
	p, q, r := b.Search.QueueDepth()
	return fmt.Sprintf("%d waiting (debounce), %d queued, %d indexing", p, q, r)
}

// reindexCommand is `functl reindex [repo]`: admins only.
func (t *tree) reindexCommand() *cobra.Command {
	return t.adminLeaf("reindex [repo]", "rebuild the search index (all repositories if none given)",
		cobra.MaximumNArgs(1), reindex)
}
