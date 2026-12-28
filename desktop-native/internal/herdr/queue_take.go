package herdr

import (
	"context"
	"errors"
	"fmt"
)

// ErrQueueTaken: the agent took the queued messages in before they could be
// taken back.
var ErrQueueTaken = errors.New("the agent has taken the message in already")

// TakeQueued has the pane's agent give back the messages that wait in its
// queue, and returns their words.
func (b *ChatBackend) TakeQueued(ctx context.Context, paneID string) (string, error) {
	r, err := b.Post(ctx, "/api/herdr/queue/take", map[string]string{"pane_id": paneID})
	if err != nil {
		return "", err
	}
	m := chatJmap(r.JSON)
	if e := chatJmap(m["error"]); e != nil {
		if e["code"] == "queue_empty" {
			return "", ErrQueueTaken
		}
		if msg, _ := e["message"].(string); msg != "" {
			return "", errors.New(msg)
		}
	}
	text, ok := m["text"].(string)
	if !r.OK || !ok {
		return "", fmt.Errorf("The computer answered with HTTP %d.", r.Status)
	}
	return text, nil
}
