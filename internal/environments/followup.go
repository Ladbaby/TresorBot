package environments

// A follow-up turn carries a delegated answer back into the conversation that
// asked for it.
//
// Delegation used to be answered by the sender's own turn: the tool call blocked
// until the recipient settled, so the result existed only as an HTTP response
// body. Long work outlives that request, and when it did the answer was lost even
// though the work had finished. The child now settles on its own and its answer
// arrives here as an ordinary new turn, which inherits history, delivery, retry
// and /stop semantics without any special case downstream.

import (
	"encoding/json"
	"fmt"
	"strings"

	"tresorbot/internal/store"
)

// AdmitFollowUp appends a turn to a conversation on behalf of a settled child.
//
// The bot is named explicitly rather than resolved from the instance: the answer
// belongs to the bot that delegated, and the user may have switched the chat to a
// different bot with /models while the child was working.
//
// dedupeKey must identify the child (e.g. "followup:<child id>"), not the turn
// content, so a redelivered settle cannot answer twice. It returns the admitted
// (or already admitted) task and whether this call created it.
func (i *Intake) AdmitFollowUp(instance, botID, conversation, dedupeKey, text string) (store.Task, bool, error) {
	if instance == "" || botID == "" || conversation == "" || dedupeKey == "" {
		return store.Task{}, false, fmt.Errorf("follow-up: %w", store.ErrInvalid)
	}
	if strings.TrimSpace(text) == "" {
		return store.Task{}, false, fmt.Errorf("follow-up: %w", store.ErrInvalid)
	}
	bot, err := i.Store.GetBot(botID)
	if err != nil {
		return store.Task{}, false, err
	}
	if !bot.Enabled {
		return store.Task{}, false, store.ErrDisabled
	}
	scope := "input:" + instance
	sessionID := "input:" + instance + ":" + conversation
	rendered, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return store.Task{}, false, err
	}
	task, created, err := i.admitTurn(scope, bot, sessionID, dedupeKey, rendered)
	if err != nil {
		return store.Task{}, false, err
	}
	// Mirror what Admit does for a turn it accepts. The allow-list entry is what
	// lets the answer be delivered at all, so it is written before the turn can
	// finish rather than after.
	if err := i.Store.RecordInboundConversation(instance, conversation, "delegated result"); err != nil {
		i.logf("input %q could not record conversation %q for a follow-up: %v", instance, conversation, err)
	}
	if created {
		i.logf("input %q admitted follow-up %q as task %s for bot %s", instance, dedupeKey, task.ID, bot.Alias)
		if i.Wake != nil {
			i.Wake()
		}
	}
	return task, created, nil
}
