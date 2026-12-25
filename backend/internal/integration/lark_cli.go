package integration

import (
	"errors"
	"regexp"
	"time"
)

// CLI content is already rendered text, unlike the JSON body in a webhook.
type LarkCLIMessage struct {
	Message
	Content   string       `json:"content"`
	Updated   bool         `json:"updated"`
	ReplyTo   string       `json:"reply_to"`
	Link      string       `json:"message_app_link"`
	Resources []Attachment `json:"resources"`
}

var cliMessageID = regexp.MustCompile(`^om_[A-Za-z0-9_-]+$`)
var cliThreadID = regexp.MustCompile(`^omt_[A-Za-z0-9_-]+$`)

func cliTime(v string) time.Time {
	// The host runs lark-cli with TZ=UTC. The shortcut prints local wall time.
	for _, layout := range []string{time.RFC3339Nano, time.DateTime, "2006-01-02 15:04"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC()
		}
	}
	return platformTime(v)
}

func (m LarkCLIMessage) ArchiveEvent(chat string) (Event, error) {
	at := cliTime(m.CreateTime)
	if at.IsZero() || !cliMessageID.MatchString(m.MessageID) ||
		(m.ChatID != "" && m.ChatID != chat) || (m.ThreadID != "" && !cliThreadID.MatchString(m.ThreadID)) {
		return Event{}, errors.New("飞书消息标识、时间或所属群不正确")
	}
	rev := at
	if m.UpdateTime != "" {
		rev = cliTime(m.UpdateTime)
		if rev.IsZero() {
			return Event{}, errors.New("飞书消息更新时间无效")
		}
	}
	parent := m.ParentID
	if parent == "" {
		parent = m.ReplyTo
	}
	ev := Event{
		ChannelID: chat, ChatType: "group", MessageID: m.MessageID, MessageType: m.MessageType,
		ThreadID: m.ThreadID, RootID: m.RootID, ParentID: parent, ActorID: m.Sender.ID,
		Bot:        m.Sender.SenderType != "" && m.Sender.SenderType != "user",
		OccurredAt: at, SourceRevision: rev.Format(time.RFC3339Nano), Deleted: m.Deleted, SourceURL: Redact(m.Link),
	}
	if !m.Deleted {
		ev.Text = Redact(m.Content)
		for _, mention := range m.Mentions {
			if mention.ID != "" {
				ev.MentionedUserIDs = append(ev.MentionedUserIDs, mention.ID)
			}
		}
		for _, r := range m.Resources {
			if r.Key == "" || (r.Type != "file" && r.Type != "image") {
				return Event{}, errors.New("飞书附件引用无效")
			}
			r.Name = Redact(r.Name)
			ev.Attachments = append(ev.Attachments, r)
		}
	}
	return ev, nil
}
