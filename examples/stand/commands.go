// Команды стенда: запуск и привязка сессий, ответы, остановка, чтение store и
// метрик, рестарт процесса над тем же хранилищем и печать потока событий.
package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/trash2bin/agentygo/agent"
	"github.com/trash2bin/agentygo/core"
)

func (s *stand) command(name, rest string) bool {
	switch name {
	case "/help":
		s.help()
	case "/quit", "/exit":
		return true
	case "/start":
		if rest == "" {
			s.printf("usage: /start <text>\n")
			return false
		}
		s.startSession("", rest, false)
	case "/ephemeral":
		if rest == "" {
			s.printf("usage: /ephemeral <text>\n")
			return false
		}
		s.startSession("", rest, true)
	case "/continue":
		fields := strings.Fields(rest)
		if len(fields) < 2 {
			s.printf("usage: /continue <conversation-id> <text>\n")
			return false
		}
		s.startSession(fields[0], strings.TrimSpace(strings.TrimPrefix(rest, fields[0])), false)
	case "/attach":
		s.attach(rest)
	case "/reply":
		s.reply(rest)
	case "/decline":
		s.decline()
	case "/pause":
		s.pause()
	case "/stop":
		s.stop(rest)
	case "/state":
		s.state(rest)
	case "/list":
		s.list()
	case "/dump":
		s.dump(rest)
	case "/metrics":
		s.metricsView()
	case "/restart":
		s.restart()
	case "/orphan":
		s.orphan()
	default:
		s.printf("unknown command %s; /help for commands\n", name)
	}
	return false
}

func (s *stand) help() {
	s.printf(`commands:
  <text>                        start a new session (conversation) with the system prompt
  /start <text>                 same as bare text
  /ephemeral <text>             start an ephemeral session: no conversation, history or state
  /continue <conv-id> <text>    start a session continuing an existing conversation
  /attach <session-id>          attach/rebind the event channel (live or after /restart)
  /reply <text>                 answer the pending ask_user questionnaire
  /decline                      decline the pending ask_user questionnaire
  /pause                        stop draining the attached channel (front stopped reading)
  /stop <session-id>            stop a live or stored session
  /state <session-id>           print Service.State(ctx, id, user)
  /list                         known sessions: status, active flag, pending input
  /dump <session-id>            state, raw history, model context, result and usage records
  /metrics                      events_dropped, events_discarded_on_rebind and admission metrics
  /restart                      rebuild the service over the same store (paused sessions survive)
  /orphan                       seed a stored running session as if its process had died
  /quit                         exit

demo tools: count_words (CallLimit 3), divide (fails on b=0 with failure=tool_error).
Try: "divide 10 by 0", "count words in: one two three", "ask me a question with two choices".
flags: -invalid-tool adds a broken provider tool (start refused unless -skip-invalid).
`)
}

func (s *stand) startSession(conversationID, text string, ephemeral bool) {
	request := agent.StartRequest{
		FrontID: "cli", UserID: s.env.cfg.userID, ConversationID: conversationID,
		SystemPrompt: s.env.cfg.systemPrompt, Text: text, Ephemeral: ephemeral,
		Tools: demoTools(s.env.cfg, s.env.logger),
	}
	session, err := s.service.Start(s.ctx, request)
	if err != nil {
		s.printf("start failed: %v\n", err)
		return
	}
	s.remember(session.ID, session.ConversationID, ephemeral)
	s.attachWatch(session)
	s.printf("started session=%s conversation=%s ephemeral=%v\n", session.ID, session.ConversationID, ephemeral)
}

func (s *stand) attach(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		s.printf("usage: /attach <session-id>\n")
		return
	}
	s.stopWatching()
	session, err := s.service.Attach(s.ctx, sessionID, s.env.cfg.userID)
	if err != nil {
		s.printf("attach failed: %v\n", err)
		return
	}
	info, known := s.knownSession(session.ID)
	if !known {
		info = knownSession{conversation: session.ConversationID}
	}
	s.remember(session.ID, info.conversation, info.ephemeral)
	s.attachWatch(session)
	s.printf("attached session=%s conversation=%s\n", session.ID, session.ConversationID)
}

func (s *stand) reply(text string) {
	id := s.attachedID()
	if id == "" {
		s.printf("no attached session; /attach <session-id> first\n")
		return
	}
	interaction := s.pendingFor(id)
	if interaction == nil {
		s.printf("session %s has no pending questionnaire in this channel; /attach it to receive Interaction again\n", id)
		return
	}
	reply := core.Reply{}
	for _, question := range interaction.FreeText {
		reply.Answers = append(reply.Answers, core.Answer{QuestionID: question.ID, Text: text})
	}
	for _, question := range interaction.Choices {
		reply.Answers = append(reply.Answers, core.Answer{QuestionID: question.ID, Values: []string{text}})
	}
	if err := s.service.Reply(s.ctx, id, s.env.cfg.userID, reply); err != nil {
		s.printf("reply failed: %v\n", err)
		return
	}
	s.setPending(id, nil)
	s.printf("reply sent to %s\n", id)
}

func (s *stand) decline() {
	id := s.attachedID()
	if id == "" {
		s.printf("no attached session; /attach <session-id> first\n")
		return
	}
	if err := s.service.Reply(s.ctx, id, s.env.cfg.userID, core.Reply{Declined: true}); err != nil {
		s.printf("decline failed: %v\n", err)
		return
	}
	s.setPending(id, nil)
	s.printf("declined questionnaire of %s\n", id)
}

func (s *stand) pause() {
	id := s.stopWatching()
	if id == "" {
		s.printf("nothing attached\n")
		return
	}
	s.printf("front stopped reading %s: events now buffer and then drop; use /attach %s to rebind\n", id, id)
}

func (s *stand) stop(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		s.printf("usage: /stop <session-id>\n")
		return
	}
	if err := s.service.Stop(s.ctx, sessionID, s.env.cfg.userID); err != nil {
		s.printf("stop failed: %v\n", err)
		return
	}
	s.printf("stopped %s\n", sessionID)
}

func (s *stand) state(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		s.printf("usage: /state <session-id>\n")
		return
	}
	state, err := s.service.State(s.ctx, sessionID, s.env.cfg.userID)
	if err != nil {
		s.printf("state failed: %v\n", err)
		return
	}
	s.printJSON("state", state)
}

func (s *stand) list() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.known))
	for id := range s.known {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	slices.Sort(ids)
	if len(ids) == 0 {
		s.printf("no sessions yet\n")
		return
	}
	attached := s.attachedID()
	for _, id := range ids {
		info, _ := s.knownSession(id)
		mark := " "
		if id == attached {
			mark = "*"
		}
		active := info.conversation != "" && s.service.Active(info.conversation, s.env.cfg.userID)
		state, err := s.service.State(s.ctx, id, s.env.cfg.userID)
		status := string(state.Status)
		pending := ""
		if state.PendingInput != nil {
			pending = state.PendingInput.ID
		}
		if err != nil {
			if info.ephemeral {
				status = "ephemeral"
			} else {
				status = "?"
			}
		}
		s.printf("%s session=%s conv=%s status=%s active=%v pending=%q ephemeral=%v\n",
			mark, id, info.conversation, status, active, pending, info.ephemeral)
	}
}

func (s *stand) dump(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		s.printf("usage: /dump <session-id>\n")
		return
	}
	state, err := s.service.State(s.ctx, sessionID, s.env.cfg.userID)
	if err != nil {
		s.printf("state: %v\n", err)
	} else {
		s.printJSON("state", state)
	}
	if info, ok := s.knownSession(sessionID); ok && info.conversation != "" {
		history, err := s.env.mem.LoadHistory(s.ctx, info.conversation)
		if err != nil {
			s.printf("load history: %v\n", err)
		} else {
			s.printJSON("history (raw LoadHistory)", history)
		}
		contextMessages, err := s.env.mem.LoadContext(s.ctx, info.conversation)
		if err != nil {
			s.printf("load context: %v\n", err)
		} else {
			s.printJSON("context (model LoadContext)", contextMessages)
		}
	}
	var records []any
	for _, record := range s.env.mem.SessionRecords() {
		if record.ID == sessionID {
			records = append(records, record)
		}
	}
	s.printJSON("session records", records)
	var usage []any
	totalCost := 0.0
	for _, record := range s.env.mem.UsageRecords() {
		if record.SessionID == sessionID {
			usage = append(usage, record)
			totalCost += record.Usage.CostUSD
		}
	}
	s.printJSON("usage records", usage)
	s.printf("usage records: %d, cost: %.6f\n", len(usage), totalCost)
}

func (s *stand) metricsView() {
	for _, name := range []string{
		"events_dropped", "events_discarded_on_rebind",
		"sessions_active", "sessions_admitted", "admission_rejected",
	} {
		s.printf("%s = %v\n", name, s.metrics.Value(name))
	}
}

func (s *stand) restart() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.known))
	for id := range s.known {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	slices.Sort(ids)
	var active []string
	for _, id := range ids {
		info, _ := s.knownSession(id)
		if info.conversation != "" && s.service.Active(info.conversation, s.env.cfg.userID) {
			active = append(active, id)
		}
	}
	if len(active) > 0 {
		s.printf("active sessions must finish or park first; still running: %s\n", strings.Join(active, ", "))
		return
	}
	s.stopWatching()
	service, metrics, err := s.env.newProcess()
	if err != nil {
		s.printf("restart failed: %v\n", err)
		return
	}
	s.service = service
	s.metrics = metrics
	s.printf("restarted over the same store: channels and in-memory sessions are gone, parked sessions wait in the store\n")
}

func (s *stand) orphan() {
	budget, err := s.env.mem.ResolveBudget(s.ctx, s.env.cfg.userID)
	if err != nil {
		s.printf("resolve budget: %v\n", err)
		return
	}
	now := time.Now()
	suffix := fmt.Sprintf("%d", now.UnixNano())
	id := "orphan-" + suffix
	conversation := "conv-orphan-" + suffix
	err = s.env.mem.CreateConversation(s.ctx, core.Conversation{
		ID: conversation, UserID: s.env.cfg.userID,
		CreatedAtUnix: now.Unix(), UpdatedAtUnixMillis: now.UnixMilli(),
	})
	if err != nil {
		s.printf("create conversation: %v\n", err)
		return
	}
	state := core.SessionState{
		ID: id, UserID: s.env.cfg.userID, ConversationID: conversation,
		Status: core.StatusRunning, Budget: budget, Turns: 2, ToolCalls: 1,
		ToolCounts: map[string]int{"count_words": 1},
		Usage: core.Usage{
			InputTokens: 1200, OutputTokens: 350, CostUSD: 0.0123,
		},
		UpdatedAtUnix: now.Unix(), CommitSeq: 1,
	}
	if err := s.env.mem.CommitTurn(s.ctx, state, nil); err != nil {
		s.printf("commit orphan state: %v\n", err)
		return
	}
	s.remember(id, conversation, false)
	s.printf("seeded stored running session=%s conv=%s: try /state, /attach or /stop\n", id, conversation)
}

func (s *stand) printJSON(label string, value any) {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		s.printf("%s: marshal: %v\n", label, err)
		return
	}
	s.printf("%s:\n%s\n", label, raw)
}

func (s *stand) drain(session agent.Session, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case event, ok := <-session.Events:
			if !ok {
				return
			}
			s.printEvent(event)
		}
	}
}

func (s *stand) printEvent(event core.Event) {
	prefix := "[" + shortID(event.SessionID) + "] "
	switch event.Kind {
	case core.EventToolStarted:
		s.printf("%stool_started %s call=%s\n", prefix, event.ToolName, event.ToolCallID)
	case core.EventToolFinished:
		if event.Failure != "" {
			s.printf("%stool_finished %s call=%s failure=%s error=%q\n", prefix, event.ToolName, event.ToolCallID, event.Failure, event.Error)
		} else {
			s.printf("%stool_finished %s call=%s ok\n", prefix, event.ToolName, event.ToolCallID)
		}
	case core.EventToolArgsDelta:
		// фрагменты аргументов не печатаем построчно, чтобы не топить вывод
	case core.EventInteraction:
		s.setPending(event.SessionID, event.Interaction)
		s.printf("%sinteraction id=%s\n", prefix, event.Interaction.ID)
		if event.Interaction.Title != "" {
			s.printf("  %s\n", event.Interaction.Title)
		}
		for _, question := range event.Interaction.FreeText {
			s.printf("  free_text id=%s title=%q required=%v\n", question.ID, question.Title, question.Required)
		}
		for _, question := range event.Interaction.Choices {
			options := make([]string, 0, len(question.Options))
			for _, option := range question.Options {
				options = append(options, option.ID+"="+option.Label)
			}
			s.printf("  choices id=%s title=%q options=[%s] multiple=%v required=%v\n",
				question.ID, question.Title, strings.Join(options, ", "), question.Multiple, question.Required)
		}
		s.printf("  answer with /reply <text> or /decline\n")
	case core.EventCompleted:
		raw, _ := json.Marshal(event.Result)
		s.setPending(event.SessionID, nil)
		s.printf("%scompleted result=%s\n", prefix, raw)
	case core.EventFailed:
		s.setPending(event.SessionID, nil)
		s.printf("%sfailed: %s\n", prefix, event.Error)
	case core.EventCancelled, core.EventSuperseded, core.EventExpired, core.EventFinalText, core.EventBudget, core.EventStatus:
		if event.Kind == core.EventFinalText || event.Kind == core.EventBudget || event.Kind == core.EventStatus {
			s.printf("%s%s %s\n", prefix, event.Kind, event.Text)
			return
		}
		s.setPending(event.SessionID, nil)
		s.printf("%s%s\n", prefix, event.Kind)
	case core.EventText:
		s.printf("%stext %s\n", prefix, event.Text)
	case core.EventThinking:
		s.printf("%sthinking %s\n", prefix, event.Text)
	default:
		s.printf("%s%s %s\n", prefix, event.Kind, event.Text)
	}
}

func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}
