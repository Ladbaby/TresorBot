package sun

import (
	"encoding/json"
	"strings"

	"tresorbot/internal/store"
)

// botInstructions composes the system prompt a bot turn runs with.
//
// It is the one place the bot's identity is written down, so the two paths that
// answer for a bot do not drift apart again: a plain conversation (the managed
// tools decision returned to Tresor) and an agent turn on an Earth (delivered
// with the assignment). Both get the bot's own instructions from the owner, the
// guidance for the tool surface it actually has, the memory index, and any
// handover summary left by a runtime switch.
//
// The memory index is built per call and never stored in a task snapshot: a
// snapshot is part of a conversation's execution context and is compared on
// every later admission, so a document written mid-conversation would make the
// next message look like a changed bot and be rejected.
func (a *Application) botInstructions(bot store.Bot, conversationKey string, onEarth bool) string {
	var b strings.Builder
	if bot.IsWorker() {
		// Worker: no memory, no delegation, no conversation of its own. It
		// receives one delegated task and returns one answer to its caller.
		b.WriteString("You are the bot " + bot.Name + ". You have been given one delegated task by another bot; do the work and return your final message as the reply. Include only the context you intend to share.")
	} else {
		b.WriteString("You are the bot " + bot.Name + ". Use TresorBotMemoryList, TresorBotMemoryRead and TresorBotMemoryWrite for durable memory. Private memory belongs to this bot; shared writes require permission. Use TresorBotContactsList to discover permitted recipients and TresorBotSendMessage for explicitly requested communication; it runs the recipient on an Earth and waits for its reply. Include only the context you intend to share. Read revisions before modifying existing Markdown.")
		if onEarth {
			b.WriteString(" This conversation currently runs on an agent runtime; if the person asks to move it back to a plain conversation or to another machine, use TresorBotRuntimeSwitch with a compacted_conversation summary, since the next runtime starts with no other history.")
		} else {
			b.WriteString(" You answer as a conversation unless this conversation has been switched to an agent runtime; use TresorBotRuntimeSwitch only when the person asks for a machine or the work plainly needs one, since switching is expensive and loses the prompt cache.")
		}
	}
	if own := strings.TrimSpace(bot.Instructions); own != "" {
		b.WriteString("\n\n" + own)
	}
	if !bot.IsWorker() {
		if index, err := a.memory.Index(bot.ID, bot.ID); err == nil && strings.TrimSpace(index) != "" {
			b.WriteString("\n\n" + index)
		}
	}
	// A conversation that arrived here from another runtime has a handover
	// summary as its only history. It goes last, below the bot's own identity
	// and memory, so the bot knows who it is before it reads what happened.
	if conversationKey != "" {
		if rt, err := a.store.GetConversationRuntime(bot.ID, conversationKey); err == nil && strings.TrimSpace(rt.Compacted) != "" {
			b.WriteString("\n\n" + store.CompactionHeading + rt.Compacted)
		}
	}
	return b.String()
}

// earthInstructions is the prompt for an assignment being dispatched to an
// Earth. The bot row is read live so the owner's latest instructions and memory
// index are used; the snapshot still decides adapter, workspace and runner.
func (a *Application) earthInstructions(task store.Task) string {
	var snapshot store.Bot
	if json.Unmarshal(task.Snapshot, &snapshot) != nil || snapshot.ID == "" {
		return ""
	}
	bot := snapshot
	if live, err := a.store.GetBot(snapshot.ID); err == nil {
		bot = live
	}
	return a.botInstructions(bot, conversationKeyForTask(task), true)
}
