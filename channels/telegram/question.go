package telegram

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/types"
)

// A question of the agent (the Ask tool) is sent with one button per suggested
// answer. Pressing one sends that answer as the person's message. Nothing about
// an open question is kept here: the answer is read from the pressed message's
// own buttons, so a question survives a restart; any typed message answers it
// too.

// buttonPrefix marks the callback data of an answer's button ("ask:<index>").
const buttonPrefix = "ask:"

// maxButtonRunes is what a phone shows of a full-width button; with a longer
// answer the message lists them all as well.
const maxButtonRunes = 32

// sendQuestion posts a question with its buttons, or as numbered text when
// Telegram refuses them.
func sendQuestion(ctx context.Context, c *Channel, chat int64, q types.Question) {
	text := q.Question
	kb := &InlineKeyboard{}
	for i, o := range q.Options {
		kb.Rows = append(kb.Rows, []InlineButton{{Text: o, Data: buttonPrefix + strconv.Itoa(i)}})
		if utf8.RuneCountInString(o) > maxButtonRunes {
			text = q.Text()
		}
	}
	// The buttons go under the last part of a question longer than a message.
	chunks := splitMessage(text)
	last := chunks[len(chunks)-1]
	for _, chunk := range chunks[:len(chunks)-1] {
		sendText(ctx, c, chat, chunk)
	}
	err := c.bot.SendMessageWithButtons(ctx, chat, toMarkdownV2(last), "MarkdownV2", kb)
	if err != nil && errorCode(err) == 400 {
		err = c.bot.SendMessageWithButtons(ctx, chat, last, "", kb)
	}
	if err != nil {
		c.logger.Error("telegram-channel", "question", "chat", chat, "error", err.Error(), "action", "sending it as text")
		sendText(ctx, c, chat, q.Text())
		return
	}
	c.logger.Info("telegram-channel", "question", "chat", chat, "text", oneLine(q.Question, 200), "options", len(q.Options))
}

// handleButton turns a trusted user's press into a prompt with the answer's
// text, from the same chat and sender as if they had written it. The message
// then shows the choice and loses its buttons. answered holds the questions
// already answered this way, so a double press (the second one may arrive before
// the edit) is one answer; it belongs to the poll loop, the only caller.
func (c *Channel) handleButton(ctx context.Context, cq *CallbackQuery, answered map[string]bool) {
	pctx, cancel := context.WithTimeout(ctx, postTimeout)
	defer cancel()
	notice := ""
	defer func() { _ = c.bot.AnswerCallback(pctx, cq.ID, notice) }()

	if cq.From == nil || cq.From.IsBot || cq.Message == nil {
		return
	}
	me, err := c.self(ctx)
	if err != nil {
		return
	}
	user := strings.ToLower(cq.From.Username)
	c.mu.Lock()
	ok := user != "" && c.allowed[strconv.FormatInt(me.ID, 10)][user]
	deliver := c.deliver
	c.mu.Unlock()
	if !ok || deliver == nil {
		c.logger.Warn("telegram-channel", "ignored", "chat", cq.Message.Chat.ID, "user", "@"+cq.From.Username, "reason", "not a trusted user")
		notice = "⛔ You are not allowed to use this bot."
		return
	}
	m := cq.Message
	answer, ok := pressedAnswer(m, cq.Data)
	if !ok {
		notice = "This question is no longer available: write your answer."
		return
	}
	key := fmt.Sprintf("%d/%d", m.Chat.ID, m.MessageID)
	if answered[key] {
		return
	}
	answered[key] = true

	c.logger.Info("telegram-channel", "prompt", "chat", m.Chat.ID, "user", "@"+cq.From.Username, "text", oneLine(answer, 200), "button", true)
	deliver(agent.Inbound{
		Text:   buildPrompt(answer, nil),
		Origin: types.Origin{}.With(types.AttrChat, strconv.FormatInt(m.Chat.ID, 10)).With(types.AttrUser, "@"+cq.From.Username),
	})
	// The choice goes after the text, so the formatting's offsets still hold.
	if err := c.bot.EditText(pctx, m.Chat.ID, m.MessageID, m.Text+"\n\n✅ "+answer, m.Entities); err != nil {
		c.logger.Warn("telegram-channel", "question_edit", "chat", m.Chat.ID, "error", err.Error())
		_ = c.bot.RemoveButtons(pctx, m.Chat.ID, m.MessageID)
	}
}

// pressedAnswer is the text of the button of m that carries data.
func pressedAnswer(m *Message, data string) (string, bool) {
	if m.ReplyMarkup == nil || !strings.HasPrefix(data, buttonPrefix) {
		return "", false
	}
	for _, row := range m.ReplyMarkup.Rows {
		for _, b := range row {
			if b.Data == data && b.Text != "" {
				return b.Text, true
			}
		}
	}
	return "", false
}
