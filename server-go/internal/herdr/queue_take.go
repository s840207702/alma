package herdr

// Taking back what waits in Claude Code's queue. Alma shows the messages sent
// while the agent works, but they stand in the agent: one with a slip in it
// could only go out as it was. Claude Code gives them back on ↑, all at once,
// into its input box; this presses it, reads the words and empties the box,
// so that they are changed in Alma's composer and sent again.
//
// The words come from the session file, not the screen, which shows a long
// message as "[Pasted text #1 +15 lines]". And only the file says that ↑ did
// it: with nothing in the queue any more, the same key brings up the last
// message sent, which the agent has already.

import (
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/yetone/alma/server-go/internal/herdrtranscript"
	"github.com/yetone/alma/server-go/internal/httpx"
	"github.com/yetone/alma/server-go/internal/lazyre"
)

// claudeImageMark stands for an image in a message to Claude Code, which
// keeps the image itself: its words alone would come back without it.
var claudeImageMark = lazyre.New(`\[Image #\d+\]`)

func holdsImage(q []herdrtranscript.QueuedMessage) bool {
	return slices.ContainsFunc(q, func(m herdrtranscript.QueuedMessage) bool { return claudeImageMark.MatchString(m.Text) })
}

// markEditable says of the messages in Claude Code's queue that they can be
// taken back. They come back together, so one with an image keeps them all.
func markEditable(q []herdrtranscript.QueuedMessage) {
	if holdsImage(q) {
		return
	}
	for i := range q {
		q[i].Editable = true
	}
}

const (
	queueTakeStep = 100   // ms between looks at the session file
	queueTakeWait = 3_000 // ms the agent has to give the messages back
)

var errQueueTaken = &RPCError{Code: "queue_empty", Message: "the agent has taken the message in already"}

// takeQueued has the Claude Code in pane give back what waits in its queue,
// and returns the user's words, oldest first.
func (r *Runtime) takeQueued(pane string, t *herdrtranscript.Transcript) (string, error) {
	r.queueTake.Lock() // a second ↑ would bring up the last message sent
	defer r.queueTake.Unlock()
	const timeout = 10 * time.Second
	screen := func() (string, error) {
		res, err := r.Calls.Call("pane.read", obj("pane_id", pane, "source", "visible", "format", "text"), timeout)
		if err != nil {
			return "", err
		}
		text, _ := paneReadText(res)
		return text, nil
	}
	// clearBox empties the agent's input box, and says whether it held any.
	clearBox := func() (held bool, err error) {
		for range 4 {
			sc, err := screen()
			if err != nil {
				return held, err
			}
			draft := ComposerDraft("claude", sc)
			if draft == "" {
				return held, nil
			}
			held = true
			if _, err := r.Calls.Call("pane.send_text", obj("pane_id", pane, "text", ClearDraftBytes(draft, false)), timeout); err != nil {
				return held, err
			}
			r.Calls.pause(80)
		}
		return held, nil
	}

	before, old, err := t.Queue()
	if err != nil {
		return "", err
	}
	if len(before) == 0 {
		return "", errQueueTaken
	}
	if holdsImage(before) {
		return "", &RPCError{Code: "queue_image", Message: "a waiting message has an image, which would be lost"}
	}
	sc, err := screen()
	if err != nil {
		return "", err
	}
	if _, box := ClaudeComposer(sc); !box || WaitsOnPerson(sc) || PickerOpen(sc) {
		return "", &RPCError{Code: "agent_blocked", Message: "The agent is waiting on a choice: answer the question on screen first."}
	}
	// ↑ in a draft of lines only moves the caret. The draft goes, as it does
	// for a message sent from here.
	if _, err := clearBox(); err != nil {
		return "", err
	}
	if _, err := r.Calls.Call("pane.send_keys", obj("pane_id", pane, "keys", []any{"up"}), timeout); err != nil {
		return "", err
	}

	seen := map[string]bool{}
	for _, m := range old {
		seen[m.ID] = true
	}
	var back []herdrtranscript.WithdrawnMessage
	var waiting []herdrtranscript.QueuedMessage
	for waited := 0; waited < queueTakeWait; waited += queueTakeStep {
		r.Calls.pause(queueTakeStep)
		now, withdrawn, err := t.Queue()
		if err != nil {
			continue // read again
		}
		waiting = now
		back = slices.DeleteFunc(withdrawn, func(m herdrtranscript.WithdrawnMessage) bool { return seen[m.ID] })
		if len(back) > 0 || len(waiting) == 0 {
			break
		}
	}
	if len(back) == 0 && len(waiting) == 0 {
		r.Calls.pause(150) // the last message sent may be on its way into the box
	}
	held, err := clearBox()
	if err != nil {
		log.Printf("[herdr] emptying %s's input box failed: %v", pane, err)
	}
	var words []string
	switch {
	case len(back) > 0:
		for _, m := range back {
			if m.Human {
				words = append(words, m.Text)
				continue
			}
			// Another agent's note came back along with them: it still goes.
			if _, err := r.Calls.Call("agent.prompt", obj("target", pane, "text", m.Raw), 15*time.Second); err != nil {
				log.Printf("[herdr] sending a note back to %s failed: %v", pane, err)
			}
		}
	case len(waiting) == 0:
		return "", errQueueTaken
	case held:
		// The box had them and the file doesn't say so yet (another
		// machine's comes late): they are out of the queue all the same.
		for _, m := range waiting {
			words = append(words, m.Text)
		}
	}
	if len(words) == 0 {
		return "", &RPCError{Code: "queue_kept", Message: "the agent didn't give the message back"}
	}
	return strings.Join(words, "\n"), nil
}

// queueTakeRoute is POST /api/herdr/queue/take {pane_id}: {ok, text}, the
// messages taken back out of the agent's queue.
func (s *Service) queueTakeRoute(w http.ResponseWriter, r *http.Request, body []byte, over bool) error {
	b, ok := b88Body(r, body, over)
	if !ok || s.Transcript == nil || s.Runtime == nil {
		return httpx.ErrDefer
	}
	pane, _ := b.Val("pane_id").(string)
	if pane == "" {
		rpcError(w, r, http.StatusBadRequest, "bad_request", "expected {pane_id}")
		return nil
	}
	path, format, _, code, found, err := s.Transcript(r.Context(), pane)
	if err != nil || !found {
		return httpx.ErrDefer
	}
	if code == "" && format != herdrtranscript.Claude {
		code = "not_supported"
	}
	if code != "" {
		rpcError(w, r, http.StatusOK, code, "this agent doesn't give its queue back")
		return nil
	}
	text, err := s.Runtime.takeQueued(pane, &herdrtranscript.Transcript{Path: path, Format: format})
	if err != nil {
		re := &RPCError{}
		if !errors.As(err, &re) {
			re = &RPCError{Code: "queue_failed", Message: err.Error()}
		}
		rpcError(w, r, http.StatusOK, re.Code, re.Message)
		return nil
	}
	httpx.JSON(w, r, http.StatusOK, obj("ok", true, "text", text))
	return nil
}
