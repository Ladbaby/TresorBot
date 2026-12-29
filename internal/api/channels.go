package api

import (
	"net/http"
	"strconv"
	"strings"

	"tresorbot/internal/store"
)

// channelsRoute serves the channel tree:
//
//	/api/channels                                    GET, POST
//	/api/channels/{cid}                              GET, PUT, DELETE
//	/api/channels/{cid}/members                      PUT
//	/api/channels/{cid}/topics                       GET, POST
//	/api/channels/{cid}/topics/{tid}                 PUT, DELETE
//	/api/channels/{cid}/topics/{tid}/messages        GET, POST
//
// A channel is a group of bots; a topic is a group chat in it. Posting a
// message stores it and enqueues a round in which every member answers, so the
// POST returns at once and the client follows the replies by polling messages
// with an `after` cursor while `active` is true.
func (a *API) channelsRoute(w http.ResponseWriter, r *http.Request, parts []string) {
	if a.o.Channels == nil {
		writeErr(w, 503, "channels are not available")
		return
	}
	// parts[0] is "channels"; the rest addresses the tree.
	rest := parts[1:]
	if len(rest) == 0 {
		a.channelsCollection(w, r)
		return
	}
	cid := rest[0]
	switch len(rest) {
	case 1:
		a.channelItem(w, r, cid)
	case 2:
		switch rest[1] {
		case "members":
			a.channelMembers(w, r, cid)
		case "topics":
			a.channelTopics(w, r, cid)
		default:
			writeErr(w, 404, "not found")
		}
	case 3:
		if rest[1] != "topics" {
			writeErr(w, 404, "not found")
			return
		}
		a.channelTopicItem(w, r, cid, rest[2])
	case 4:
		if rest[1] != "topics" || rest[3] != "messages" {
			writeErr(w, 404, "not found")
			return
		}
		a.channelTopicMessages(w, r, cid, rest[2])
	default:
		writeErr(w, 404, "not found")
	}
}

func (a *API) channelsCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		list, err := a.s.ListChannels()
		respond(w, map[string]any{"channels": list}, err)
	case "POST":
		var body struct {
			Name        string   `json:"name"`
			Description string   `json:"description"`
			BotIDs      []string `json:"bot_ids"`
		}
		if !decode(w, r, &body) {
			return
		}
		channel, err := a.s.CreateChannel(body.Name, body.Description, body.BotIDs)
		if err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 201, map[string]any{"channel": channel})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func (a *API) channelItem(w http.ResponseWriter, r *http.Request, cid string) {
	switch r.Method {
	case "GET":
		channel, err := a.s.GetChannel(cid)
		respond(w, map[string]any{"channel": channel}, err)
	case "PUT":
		var body struct {
			Name        *string `json:"name"`
			Description *string `json:"description"`
			Revision    *int64  `json:"revision"`
		}
		if !decode(w, r, &body) {
			return
		}
		channel, err := a.s.GetChannel(cid)
		if err != nil {
			respond(w, nil, err)
			return
		}
		revision := channel.Revision
		if body.Revision != nil {
			revision = *body.Revision
		}
		updated, err := a.s.UpdateChannel(cid, revision, store.ChannelPatch{Name: body.Name, Description: body.Description})
		if err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, map[string]any{"channel": updated})
	case "DELETE":
		if err := a.s.DeleteChannel(cid); err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, map[string]any{"ok": true})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func (a *API) channelMembers(w http.ResponseWriter, r *http.Request, cid string) {
	if r.Method != "PUT" {
		writeErr(w, 405, "method not allowed")
		return
	}
	var body struct {
		BotIDs []string `json:"bot_ids"`
	}
	if !decode(w, r, &body) {
		return
	}
	channel, err := a.s.SetChannelMembers(cid, body.BotIDs)
	if err != nil {
		respond(w, nil, err)
		return
	}
	jsonOut(w, 200, map[string]any{"channel": channel})
}

func (a *API) channelTopics(w http.ResponseWriter, r *http.Request, cid string) {
	switch r.Method {
	case "GET":
		if _, err := a.s.GetChannel(cid); err != nil {
			respond(w, nil, err)
			return
		}
		topics, err := a.s.ListTopics(cid)
		respond(w, map[string]any{"topics": topics}, err)
	case "POST":
		var body struct {
			Title string `json:"title"`
		}
		if !decode(w, r, &body) {
			return
		}
		topic, err := a.s.CreateTopic(cid, body.Title)
		if err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 201, map[string]any{"topic": topic})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func (a *API) channelTopicItem(w http.ResponseWriter, r *http.Request, cid, tid string) {
	switch r.Method {
	case "GET":
		topic, err := a.s.GetTopic(cid, tid)
		respond(w, map[string]any{"topic": topic}, err)
	case "PUT":
		var body struct {
			Title    string `json:"title"`
			Revision *int64 `json:"revision"`
		}
		if !decode(w, r, &body) {
			return
		}
		topic, err := a.s.GetTopic(cid, tid)
		if err != nil {
			respond(w, nil, err)
			return
		}
		revision := topic.Revision
		if body.Revision != nil {
			revision = *body.Revision
		}
		updated, err := a.s.RenameTopic(cid, tid, body.Title, revision)
		if err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, map[string]any{"topic": updated})
	case "DELETE":
		if err := a.s.DeleteTopic(cid, tid); err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, map[string]any{"ok": true})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

func (a *API) channelTopicMessages(w http.ResponseWriter, r *http.Request, cid, tid string) {
	// The topic must live in this channel: a topic id from another channel must
	// not be reachable through a channel the caller happens to know.
	if _, err := a.s.GetTopic(cid, tid); err != nil {
		respond(w, nil, err)
		return
	}
	switch r.Method {
	case "GET":
		var after int64
		if raw := strings.TrimSpace(r.URL.Query().Get("after")); raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || parsed < 0 {
				writeErr(w, 400, "after must be a non-negative integer")
				return
			}
			after = parsed
		}
		limit := 0
		if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed <= 0 {
				writeErr(w, 400, "limit must be a positive integer")
				return
			}
			limit = parsed
		}
		messages, err := a.s.ListChannelMessages(tid, after, limit)
		if err != nil {
			respond(w, nil, err)
			return
		}
		active, err := a.s.ActiveRoundForTopic(tid)
		if err != nil {
			respond(w, nil, err)
			return
		}
		jsonOut(w, 200, map[string]any{"messages": messages, "active": active})
	case "POST":
		var body struct {
			Text       string `json:"text"`
			AuthorName string `json:"author_name"`
		}
		if !decode(w, r, &body) {
			return
		}
		text := strings.TrimSpace(body.Text)
		if text == "" {
			writeErr(w, 400, "text is required")
			return
		}
		if len(text) > store.MaxChannelMessageBytes {
			writeErr(w, 413, "message is too long")
			return
		}
		author := strings.TrimSpace(body.AuthorName)
		if author == "" {
			author = "You"
		}
		if len(author) > store.MaxChannelNameBytes {
			author = author[:store.MaxChannelNameBytes]
		}
		round, err := a.s.EnqueueRound(tid, channelMentionTargets(a.s, cid, text)...)
		if err != nil {
			respond(w, nil, err)
			return
		}
		message, err := a.s.AppendChannelMessage(store.ChannelMessage{
			TopicID: tid, AuthorKind: "owner", AuthorName: author, Content: text, RoundID: round.ID,
		})
		if err != nil {
			// The round is already queued; settle it as failed so the room is not
			// left with a round that answers a message nobody can see.
			_ = a.s.FinishRound(round.ID, "failed")
			respond(w, nil, err)
			return
		}
		if a.o.Channels != nil {
			a.o.Channels.Wake()
		}
		jsonOut(w, 201, map[string]any{"message": message, "round_id": round.ID, "active": true})
	default:
		writeErr(w, 405, "method not allowed")
	}
}

// channelMentionTargets maps the @mentions in a message to member bot ids.
//
// A mention is an @token where the token is a member's alias (with or without
// its "bot/" prefix) or its display name; the longest match wins so
// "@Data Bot" does not resolve as "@Data". Matching is case-insensitive.
// An empty result means nobody was named and the whole roster answers.
func channelMentionTargets(s *store.Store, channelID, text string) []string {
	if !strings.Contains(text, "@") {
		return nil
	}
	channel, err := s.GetChannel(channelID)
	if err != nil {
		return nil
	}
	// Candidate spellings per member, longest first, so a longer alias is
	// preferred over one of its prefixes.
	type candidate struct {
		spelling string
		botID    string
	}
	candidates := make([]candidate, 0, len(channel.MemberIDs)*3)
	for _, id := range channel.MemberIDs {
		bot, err := s.GetBot(id)
		if err != nil {
			continue
		}
		spellings := []string{bot.Alias, strings.TrimPrefix(bot.Alias, "bot/"), bot.Name}
		for _, spelling := range spellings {
			spelling = strings.TrimSpace(spelling)
			if spelling != "" {
				candidates = append(candidates, candidate{spelling: spelling, botID: id})
			}
		}
	}
	lower := strings.ToLower(text)
	matched := map[string]bool{}
	order := []string{}
	for i := 0; i < len(lower); i++ {
		if lower[i] != '@' {
			continue
		}
		rest := lower[i+1:]
		best := ""
		bestID := ""
		for _, c := range candidates {
			needle := strings.ToLower(c.spelling)
			if !strings.HasPrefix(rest, needle) {
				continue
			}
			// A mention ends at whitespace or punctuation; "@data" must not match
			// the "data" of "@database".
			after := rest[len(needle):]
			if after != "" && !isMentionBoundary(after[0]) {
				continue
			}
			if len(needle) > len(best) {
				best = needle
				bestID = c.botID
			}
		}
		if bestID == "" {
			continue
		}
		if !matched[bestID] {
			matched[bestID] = true
			order = append(order, bestID)
		}
		i += len(best)
	}
	return order
}

// isMentionBoundary reports whether the byte after a mention ends the token.
// Anything that cannot continue an alias (whitespace, punctuation, or a
// non-ASCII byte such as CJK punctuation) counts as the end of the mention.
func isMentionBoundary(b byte) bool {
	if b >= 0x80 {
		return true
	}
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return false
	}
	return b != '_' && b != '-' && b != '/' && b != '@'
}
