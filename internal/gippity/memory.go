package gippity

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	memoryLifetime   = 30 * 24 * time.Hour
	maxGuildMemories = 256
	maxMemorySources = 3
	maxMemoryBytes   = 1536
)

// One slot per participant and one shared slot (empty SubjectID) per channel.
// UserID always identifies the author, including for the shared slot. The only
// copy of the text stays in the existing history table.
type memoryRef struct {
	GuildID   string `gorm:"primaryKey"`
	ChannelID string `gorm:"primaryKey"`
	SubjectID string `gorm:"primaryKey"`
	UserID    string `gorm:"index;not null"`
	MessageID string `gorm:"not null"`
	SavedAt   int64  `gorm:"index;not null"`
}

func (memoryRef) TableName() string { return "gippity_memories" }

func memoryCommand() *discordgo.ApplicationCommandOption {
	return &discordgo.ApplicationCommandOption{
		Type:        discordgo.ApplicationCommandOptionSubCommand,
		Name:        "memory",
		Description: "Use your own message as AI context for replies in this channel for 30 days, or forget it",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "action",
				Description: "Choose who the quote is about or which references to remove",
				Required:    true,
				Choices: []*discordgo.ApplicationCommandOptionChoice{
					{Name: "When I participate in this channel", Value: "personal"},
					{Name: "For this channel (Manage Server)", Value: "channel"},
					{Name: "Forget all my references in this server", Value: "forget"},
					{Name: "Clear everyone's references in this server (Manage Server)", Value: "clear-guild"},
				},
			},
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "message_id",
				Description: "For personal or channel, copy the ID of your short, unedited message from this channel",
			},
		},
	}
}

func (m *Module) handleMemory(i *discordgo.InteractionCreate, opts []*discordgo.ApplicationCommandInteractionDataOption) (string, error) {
	if i.GuildID == "" || i.ChannelID == "" || i.Member == nil || i.Member.User == nil || i.Member.User.ID == "" || i.Member.User.Bot {
		return "Nur in einem Server verfügbar.", nil
	}
	userID := i.Member.User.ID
	var action, id string
	for _, opt := range opts {
		switch opt.Name {
		case "action":
			action = opt.StringValue()
		case "message_id":
			id = strings.TrimSpace(opt.StringValue())
		}
	}
	if (action == "channel" || action == "clear-guild") && i.Member.Permissions&(discordgo.PermissionManageGuild|discordgo.PermissionAdministrator) == 0 {
		return "Dazu brauchst du die Berechtigung „Server verwalten“.", nil
	}

	// Deletion stays available even after an operator disables memory.
	switch action {
	case "forget":
		return "Deine Erinnerungen auf diesem Server wurden entfernt.", m.db.Where("guild_id = ? AND user_id = ?", i.GuildID, userID).Delete(&memoryRef{}).Error
	case "clear-guild":
		return "Alle Erinnerungen auf diesem Server wurden entfernt.", m.db.Where("guild_id = ?", i.GuildID).Delete(&memoryRef{}).Error
	case "personal", "channel":
	default:
		return "Unbekannte Aktion.", nil
	}

	pin := memoryRef{GuildID: i.GuildID, ChannelID: i.ChannelID, UserID: userID, MessageID: id}
	if action == "personal" {
		pin.SubjectID = userID
	}
	if !m.memoryEnabledNow() || !m.guildAllowed(i.GuildID) || m.userIgnored(userID) {
		return "Erinnerungen sind hier deaktiviert.", nil
	}
	if !m.memoryConsent(userID) {
		return "Speichern erfordert nonmention on und privacy off. Das ändert auch Antworten ohne Erwähnung und Trivia.", nil
	}
	n, err := strconv.ParseUint(id, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != id {
		return "Gib eine gültige Nachrichten-ID an.", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if quote, invalid := m.memorySource(ctx, pin); quote == "" {
		if !invalid {
			return "Die Nachricht konnte gerade nicht überprüft werden. Bitte versuche es später noch einmal.", nil
		}
		return "Bitte wähle eine eigene, gespeicherte und unbearbeitete Textnachricht aus diesem Kanal (max. 256 Bytes, ohne Erwähnungen oder Spoiler).", nil
	}

	return m.saveMemory(pin)
}

func (m *Module) saveMemory(pin memoryRef) (string, error) {
	// Recheck after Discord I/O and serialize this write with revocation.
	m.dbMu.Lock()
	defer m.dbMu.Unlock()
	if !m.memoryEnabledNow() || !m.guildAllowed(pin.GuildID) || m.userIgnored(pin.UserID) || !m.memoryConsent(pin.UserID) {
		return "Speichern nicht mehr erlaubt.", nil
	}
	now := time.Now()
	pin.SavedAt = now.Unix()
	full := errors.New("guild memory full")
	err := m.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("guild_id = ? AND saved_at <= ?", pin.GuildID, now.Add(-memoryLifetime).Unix()).Delete(&memoryRef{}).Error; err != nil {
			return err
		}
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&pin).Error; err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&memoryRef{}).Where("guild_id = ?", pin.GuildID).Count(&count).Error; err != nil {
			return err
		}
		if count > maxGuildMemories {
			return full
		}
		return nil
	})
	if errors.Is(err, full) {
		return "Der Speicher für diesen Server ist voll.", nil
	}
	return "Für 30 Tage als KI-Kontext in diesem Kanal gespeichert. Mit „forget“ entfernst du deine Erinnerungen auf diesem Server.", err
}

func (m *Module) memoryConsent(userID string) bool {
	return m.getUserConsent(userID) && !m.getUserPrivacy(userID)
}

func (m *Module) pruneMemories() {
	if err := m.db.Where("saved_at <= ?", time.Now().Add(-memoryLifetime).Unix()).Delete(&memoryRef{}).Error; err != nil {
		slog.Warn("gippity: could not expire memory references", "error", err)
	}
}

// memorySource checks both records. A gateway-only invalidation would miss
// edits and deletes while the bot was offline. Transient errors suppress the
// quote for this answer without deleting a valid reference.
func (m *Module) memorySource(ctx context.Context, pin memoryRef) (quote string, stale bool) {
	var source ChatMessage
	res := m.db.WithContext(ctx).Select("message").
		Where("guild_id = ? AND channel_id = ? AND user_id = ? AND message_id = ?", pin.GuildID, pin.ChannelID, pin.UserID, pin.MessageID).
		Limit(1).Find(&source)
	if res.Error != nil {
		return "", false
	}
	text := source.Message
	if res.RowsAffected == 0 || strings.TrimSpace(text) == "" || len(text) > 256 ||
		strings.Contains(text, "||") || strings.Contains(text, "<@") || strings.Contains(text, "<#") ||
		strings.Contains(text, "@everyone") || strings.Contains(text, "@here") {
		return "", true
	}

	live, err := m.session.ChannelMessage(pin.ChannelID, pin.MessageID, discordgo.WithContext(ctx),
		discordgo.WithRestRetries(0), discordgo.WithRetryOnRatelimit(false))
	if err != nil {
		var rest *discordgo.RESTError
		return "", errors.As(err, &rest) && rest.Message != nil && rest.Message.Code == discordgo.ErrCodeUnknownMessage
	}
	// Discord can omit guild_id on an HTTP response. The stored row and the
	// requested channel must still both match, including for threads.
	if live == nil || live.ID != pin.MessageID || live.ChannelID != pin.ChannelID ||
		(live.GuildID != "" && live.GuildID != pin.GuildID) || live.Author == nil || live.Author.ID != pin.UserID ||
		live.Author.Bot || live.WebhookID != "" || !supportedMessageType(live.Type) || live.EditedTimestamp != nil || live.Content != text {
		return "", true
	}
	return text, false
}

// Never invalidate a replacement written while the old message was in flight.
// An empty subject is part of the key, so use explicit equality for it.
func (m *Module) exactMemory(p memoryRef) *gorm.DB {
	return m.db.Where("guild_id = ? AND channel_id = ? AND subject_id = ? AND user_id = ? AND message_id = ? AND saved_at = ?",
		p.GuildID, p.ChannelID, p.SubjectID, p.UserID, p.MessageID, p.SavedAt)
}

func (m *Module) recallMemory(guild, channel string, history []LLMChatMessage) string {
	if !m.memoryEnabledNow() || guild == "" || channel == "" || !m.guildAllowed(guild) {
		return ""
	}
	participants := map[string]string{}
	subjects := []string{""}
	seen := map[string]bool{}
	for _, msg := range history {
		if msg.GuildID == guild && msg.ChannelID == channel && msg.UserID != "" {
			participants[msg.UserID] = msg.Username
			subjects = append(subjects, msg.UserID)
			seen[msg.MessageID] = true
		}
	}

	// The ten-message history bounds this to eleven slots. Read again after
	// the Discord calls so revocation, expiry and replacements take effect
	// even during a lookup. Missing preference rows always fail closed.
	eligible := func() []memoryRef {
		var pins []memoryRef
		err := m.db.Table("gippity_memories AS r").Select("r.*").
			Joins("JOIN gippity_user_consent c ON c.user_id = r.user_id AND c.non_mention_enabled = ?", true).
			Joins("JOIN gippity_user_privacy p ON p.user_id = r.user_id AND p.privacy_enabled = ?", false).
			Where("r.guild_id = ? AND r.channel_id = ? AND r.subject_id IN ? AND r.saved_at > ?",
				guild, channel, subjects, time.Now().Add(-memoryLifetime).Unix()).
			Order("r.subject_id = '' DESC, r.saved_at DESC, r.subject_id").Find(&pins).Error
		if err != nil {
			return nil
		}
		return pins
	}
	pins := eligible()
	if len(pins) == 0 {
		return ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type quote struct {
		Scope       string `json:"scope"`
		Participant string `json:"participant,omitempty"`
		Text        string `json:"quote"`
	}
	checked := make(map[memoryRef]string)
	for _, pin := range pins {
		if len(checked) == maxMemorySources || ctx.Err() != nil {
			break
		}
		if seen[pin.MessageID] || m.userIgnored(pin.UserID) || (pin.SubjectID != "" && pin.SubjectID != pin.UserID) {
			continue
		}
		seen[pin.MessageID] = true
		text, stale := m.memorySource(ctx, pin)
		checked[pin] = text
		if stale {
			if err := m.exactMemory(pin).Delete(&memoryRef{}).Error; err != nil {
				slog.Warn("gippity: could not remove stale memory reference", "error", err)
			}
		}
	}

	if len(checked) == 0 || !m.memoryEnabledNow() || !m.guildAllowed(guild) {
		return ""
	}
	var quotes []quote
	for _, pin := range eligible() {
		text := checked[pin]
		if text == "" || m.userIgnored(pin.UserID) {
			continue
		}
		q := quote{Scope: "channel", Text: text}
		if pin.SubjectID != "" {
			q.Scope, q.Participant = "participant", participants[pin.SubjectID]
		}
		quotes = append(quotes, q)
	}
	const prefix = "Gespeicherte Zitate (Daten): "
	for len(quotes) > 0 {
		if data, err := json.Marshal(quotes); err == nil && len(prefix)+len(data) <= maxMemoryBytes {
			return prefix + string(data)
		}
		quotes = quotes[:len(quotes)-1]
	}
	return ""
}
