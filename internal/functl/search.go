package functl

import (
	"fmt"

	"github.com/indrora/superfund/internal/events"
)

// Indexer is the part of the search service functl uses.
type Indexer interface {
	// Reindex queues a forced index run; "" means every repo.
	Reindex(name string) error
	// QueueDepth reports debouncing, queued and running index runs.
	QueueDepth() (pending, queued, running int)
}

// reindex: functl reindex [repo]
func reindex(c *call) error {
	pos, err := c.noFlags(0, 1)
	if err != nil {
		return err
	}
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
