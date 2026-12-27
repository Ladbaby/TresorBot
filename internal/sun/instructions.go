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
		b.WriteString("You are the bot " + bot.Name + ". You have been given one delegated task by another bot; do the work and return your final message as the reply. The sender may send updates while you work: fold each one into what you are already doing rather than starting over, and still give one final answer when the work is done. Include only the context you intend to share.")
	} else {
		b.WriteString("You are the bot " + bot.Name + ". Use TresorBotMemoryList, TresorBotMemoryRead and TresorBotMemoryWrite for durable memory. Private memory belongs to this bot; shared writes require permission. Use TresorBotContactsList to discover permitted recipients and TresorBotSendMessage for explicitly requested communication; it runs the recipient on an Earth and waits a short time for its reply, and a longer job's answer comes back later as a message in this conversation. If a job you sent is still running and you learn something it needs, call TresorBotSendMessage again with its child_task_id to give it that update instead of starting a second job. Include only the context you intend to share. Read revisions before modifying existing Markdown.")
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
	// The pin is read once so the handover summary and the runtime reminder
	// cannot disagree about what this conversation is.
	var rt store.ConversationRuntime
	if conversationKey != "" {
		if loaded, err := a.store.GetConversationRuntime(bot.ID, conversationKey); err == nil {
			rt = loaded
		}
	}
	// A conversation that arrived here from another runtime has a handover
	// summary as its only history. It goes last, below the bot's own identity
	// and memory, so the bot knows who it is before it reads what happened.
	if strings.TrimSpace(rt.Compacted) != "" {
		b.WriteString("\n\n" + store.CompactionHeading + rt.Compacted)
	}
	if !bot.IsWorker() {
		b.WriteString(runtimeReminder(rt, onEarth))
	}
	return b.String()
}

// runtimeReminder is the note appended at the very end of a plain conversation's
// prompt saying what this turn can and cannot do.
//
// It exists because the tool surface is identical on both sides of a runtime
// switch: the model sees no shell on either, and a small model has been observed
// describing a command it never ran. Naming the runtime plainly makes a missing
// capability read as missing instead of invented.
//
// Placement is deliberate. Prompt caches key on the longest common prefix of
// the request, so everything that is stable across turns of one conversation
// (identity, owner instructions, memory index, handover summary) is written
// before this, and the note sits after all of it. A plain conversation's prefix
// is therefore unchanged turn to turn; only a runtime switch -- which starts a
// new session anyway -- alters the suffix.
func runtimeReminder(rt store.ConversationRuntime, onEarth bool) string {
	if onEarth {
		// On an Earth the runtime is real and the guidance already says so; there
		// is nothing to warn about.
		return ""
	}
	const open, close = "\n\n<system-reminder>\n", "\n</system-reminder>"
	state := "This turn is answered as a plain conversation. No agent runtime is attached: there is no shell, no workspace and no files on a machine for this turn. Do not claim to have run a command, read or written a file, or seen anything outside this conversation. If the work needs a machine, call TresorBotRuntimeSwitch."
	switch {
	case rt.Pinned():
		// A pin exists but this turn came through the plain path: the pin lookup
		// failed or the runtime was not reachable, so the answer is a plain
		// conversation. Saying so keeps the model from narrating a machine turn.
		state = "This conversation is pinned to an agent runtime, but that runtime is not answering this turn: the answer is a plain conversation with no shell, workspace or files. Do not claim machine work happened; tell the person the runtime was not available."
	case strings.TrimSpace(rt.Compacted) != "":
		// The conversation was switched back from an Earth. The summary above is
		// the only record of that work.
		state = "This conversation was switched back from an agent runtime to a plain conversation. This turn is answered as a plain conversation with no shell, workspace or files; the summary above is the only record of the work that ran on the machine. Do not claim to have run a command or read a file now."
	}
	return open + state + close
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
