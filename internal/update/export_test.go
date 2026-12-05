package update

import (
	"context"
	"errors"
)

// DrainForRollback drains the node with host name name before its rollback.
func (j *Jobs) DrainForRollback(ctx context.Context, name string) error {
	nd, err := j.reach(ctx, name)
	if err != nil {
		return err
	}
	return j.drainForRollback(ctx, nd, j.deps.Now())
}

// Interrupted tells whether err leaves the update to be resumed.
func Interrupted(err error) bool { return errors.Is(err, errInterrupted) }

// Running tells whether this manager runs an update.
func (j *Jobs) Running() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.running
}
