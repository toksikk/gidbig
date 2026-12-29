package gippity

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/toksikk/gidbig/internal/settings"
)

const memoryID = "1200000000000000000"

// Exercise DiscordGo's normal request/response path without a network client.
type memoryDiscord struct {
	messages map[string]*discordgo.Message
	reads    int
	onRead   func()
	fail     bool
	deferred bool
	reply    string
}

func (d *memoryDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	code := http.StatusOK
	var body any = struct{}{}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/callback"):
		var resp discordgo.InteractionResponse
		if err := json.NewDecoder(r.Body).Decode(&resp); err != nil {
			return nil, err
		}
		d.deferred = resp.Data != nil && resp.Data.Flags == discordgo.MessageFlagsEphemeral
	case r.Method == http.MethodPatch:
		var edit discordgo.WebhookEdit
		if err := json.NewDecoder(r.Body).Decode(&edit); err != nil {
			return nil, err
		}
		d.reply = *edit.Content
	case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/messages/"):
		d.reads++
		if d.onRead != nil {
			d.onRead()
		}
		if d.fail {
			return nil, fmt.Errorf("offline")
		}
		msg := d.messages[path.Base(r.URL.Path)]
		if msg == nil {
			code, body = 404, discordgo.APIErrorMessage{Code: discordgo.ErrCodeUnknownMessage}
		} else {
			body = msg
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(data)))}, nil
}

func memoryOptions(action, id string) []*discordgo.ApplicationCommandInteractionDataOption {
	return []*discordgo.ApplicationCommandInteractionDataOption{
		{Name: "action", Type: discordgo.ApplicationCommandOptionString, Value: action},
		{Name: "message_id", Type: discordgo.ApplicationCommandOptionString, Value: id},
	}
}

func memorySetup(t *testing.T) (*Module, *memoryDiscord, *discordgo.InteractionCreate) {
	t.Helper()
	return memorySetupAt(t, filepath.Join(t.TempDir(), "gippity.db"))
}

func memorySetupAt(t *testing.T, file string) (*Module, *memoryDiscord, *discordgo.InteractionCreate) {
	t.Helper()
	m, s := setupGippityTestAt(t, file)
	source := testGenerateMessage(memoryID)
	source.Content, source.Mentions = "Tuesdays are for climbing.", nil
	m.onMessageCreate(s, source)
	d := &memoryDiscord{messages: map[string]*discordgo.Message{memoryID: source.Message}}
	s.Client = &http.Client{Transport: d}
	i := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		Type: discordgo.InteractionApplicationCommand, GuildID: source.GuildID, ChannelID: source.ChannelID,
		Member: &discordgo.Member{User: source.Author},
		Data: discordgo.ApplicationCommandInteractionData{Name: "gippity", Options: []*discordgo.ApplicationCommandInteractionDataOption{
			{Name: "memory", Type: discordgo.ApplicationCommandOptionSubCommand, Options: memoryOptions("personal", memoryID)},
		}},
	}}
	return m, d, i
}

func allowMemory(t *testing.T, m *Module, user string) {
	t.Helper()
	m.memoryEnabled = true
	if err := m.setUserConsent(user, true); err != nil {
		t.Fatal(err)
	}
	if err := m.setUserPrivacy(user, false); err != nil {
		t.Fatal(err)
	}
}

func memoryRows(t *testing.T, m *Module, want int64) {
	t.Helper()
	var got int64
	if err := m.db.Model(&memoryRef{}).Count(&got).Error; err != nil || got != want {
		t.Fatalf("memory rows = %d, want %d, err = %v", got, want, err)
	}
}

func TestMemoryFromCommandToAnswer(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gidbig.db")
	m, d, i := memorySetupAt(t, file)
	allowMemory(t, m, i.Member.User.ID)
	m.onGippityInteractionCreate(m.session, i)
	if !d.deferred || !strings.Contains(d.reply, "30 Tage") {
		t.Fatalf("expected an ephemeral confirmation, got %q", d.reply)
	}
	memoryRows(t, m, 1)
	// Close the original connection before a fresh module reopens the file.
	m.ownsDB = true
	if err := m.Shutdown(); err != nil {
		t.Fatal(err)
	}
	m, _ = setupGippityTestAt(t, file)
	m.memoryEnabled = true
	m.session.Client = &http.Client{Transport: d}
	m.idToNameCache["user-1"] = "Alice"
	m.idToNameCache[i.ChannelID] = "general"
	m.idToNameCache[i.GuildID] = "Example"
	m.channelMembersFunc = func(*discordgo.Session, string) (string, error) { return "", nil }
	captured := captureChatCompletion(m, t)
	for n := range 10 {
		msg := testGenerateMessage(fmt.Sprint(int64(1300000000000000000) + int64(n)*1e10))
		msg.Content, msg.Mentions = "Conversation moved on", nil
		m.onMessageCreate(m.session, msg)
	}
	m.onMessageCreate(m.session, testGenerateMessage("1400000000000000000"))
	found := 0
	for _, msg := range *captured {
		if msg.OfSystem != nil && strings.Contains(msg.OfSystem.Content.OfString.Value, "climbing") {
			t.Fatal("a saved quote became a system instruction")
		}
		if msg.OfUser != nil && strings.Contains(msg.OfUser.Content.OfString.Value, "climbing") {
			got := msg.OfUser.Content.OfString.Value
			if !strings.Contains(got, `"participant":"Alice"`) || strings.Contains(got, memoryID) {
				t.Fatalf("unexpected memory context %q", got)
			}
			found++
		}
	}
	if found != 1 || d.reads != 2 {
		t.Fatalf("expected exactly one user quote and two source reads, got %d and %d", found, d.reads)
	}
}

func TestMemoryConsentAndRuntimeSwitch(t *testing.T) {
	m, d, i := memorySetup(t)
	m.settings = newRuntimeSettingsStore(t, m.db)
	mustSet(t, m.settings, settings.KeyGippityAllowedGuilds, i.GuildID)
	save := func() { m.onGippityInteractionCreate(m.session, i) }
	save()
	mustSet(t, m.settings, settings.KeyGippityMemoryEnabled, "true")
	save()
	if err := m.setUserConsent("user-1", true); err != nil {
		t.Fatal(err)
	}
	save()
	memoryRows(t, m, 0)
	if d.reads != 0 {
		t.Fatal("fetched a message without consent")
	}
	allowMemory(t, m, "user-1")
	save()
	save()
	memoryRows(t, m, 1)
	mustSet(t, m.settings, settings.KeyGippityMemoryEnabled, "false")
	history := []LLMChatMessage{{GuildID: i.GuildID, ChannelID: i.ChannelID, UserID: "user-1"}}
	if m.recallMemory(i.GuildID, i.ChannelID, history) != "" || d.reads != 2 {
		t.Fatal("runtime switch did not disable recall")
	}
	if err := m.setUserConsent("user-1", false); err != nil {
		t.Fatal(err)
	}
	memoryRows(t, m, 0)
	mustSet(t, m.settings, settings.KeyGippityMemoryEnabled, "true")
	allowMemory(t, m, "user-1")
	memoryRows(t, m, 0)
	save()
	d.onRead = func() {
		if err := m.setUserPrivacy("user-1", true); err != nil {
			t.Fatal(err)
		}
	}
	if m.recallMemory(i.GuildID, i.ChannelID, history) != "" {
		t.Fatal("recalled a quote revoked during the Discord request")
	}
	memoryRows(t, m, 0)
}

func TestMemoryExpiry(t *testing.T) {
	m, d, i := memorySetup(t)
	allowMemory(t, m, i.Member.User.ID)
	i.Member.Permissions = discordgo.PermissionManageGuild
	if _, err := m.handleMemory(i, memoryOptions("channel", memoryID)); err != nil {
		t.Fatal(err)
	}
	memoryRows(t, m, 1)
	if err := m.db.Model(&memoryRef{}).Where("guild_id = ?", i.GuildID).
		Update("saved_at", time.Now().Add(-memoryLifetime).Unix()).Error; err != nil {
		t.Fatal(err)
	}
	if m.recallMemory(i.GuildID, i.ChannelID, nil) != "" || d.reads != 1 {
		t.Fatal("expired quote reached Discord or the prompt")
	}
	m.pruneMemories()
	memoryRows(t, m, 0)
}

func TestMemoryScopeAndDeletion(t *testing.T) {
	m, d, i := memorySetup(t)
	allowMemory(t, m, "user-1")
	m.allowedGuildIDs["second"] = true
	run := func(action string) {
		t.Helper()
		if _, err := m.handleMemory(i, memoryOptions(action, memoryID)); err != nil {
			t.Fatal(err)
		}
	}
	run("channel") // no Manage Server permission
	i.Member.User = &discordgo.User{ID: "other"}
	allowMemory(t, m, "other")
	run("personal") // someone else's message
	i.Member.User = &discordgo.User{ID: "user-1"}
	i.GuildID = "second"
	run("personal") // same IDs, wrong guild
	i.GuildID = "allowed-guild"
	i.ChannelID = "thread"
	run("personal")
	i.ChannelID = "channel-1"
	memoryRows(t, m, 0)
	if d.reads != 0 {
		t.Fatal("looked up a source outside the caller's scope")
	}
	run("personal")
	memoryRows(t, m, 1)
	h := LLMChatMessage{UserID: "user-1", Username: "Alice", GuildID: i.GuildID, ChannelID: i.ChannelID}
	for _, test := range []struct {
		guild, channel string
		history        []LLMChatMessage
	}{
		{"second", i.ChannelID, []LLMChatMessage{h}},
		{i.GuildID, "thread", []LLMChatMessage{h}},
		{i.GuildID, i.ChannelID, nil},
		{i.GuildID, i.ChannelID, []LLMChatMessage{{GuildID: "second", ChannelID: i.ChannelID, UserID: "user-1"}}},
		{i.GuildID, i.ChannelID, []LLMChatMessage{{GuildID: i.GuildID, ChannelID: i.ChannelID, UserID: "user-1", MessageID: memoryID}}},
	} {
		if m.recallMemory(test.guild, test.channel, test.history) != "" || d.reads != 1 {
			t.Fatalf("unexpected personal recall for %+v", test)
		}
	}
	i.Member.Permissions = discordgo.PermissionManageGuild
	run("channel")
	memoryRows(t, m, 2)
	if s := m.recallMemory(i.GuildID, i.ChannelID, nil); !strings.Contains(s, `"scope":"channel"`) {
		t.Fatalf("expected a shared quote without the author present, got %q", s)
	}
	if s := m.recallMemory(i.GuildID, i.ChannelID, []LLMChatMessage{h}); strings.Count(s, "climbing") != 1 {
		t.Fatalf("duplicate quote %q", s)
	}
	m.ignoredUserIDs["user-1"] = true
	if m.recallMemory(i.GuildID, i.ChannelID, nil) != "" {
		t.Fatal("ignored author still present")
	}
	if err := m.db.Create(&[]memoryRef{
		{GuildID: "second", ChannelID: "other", UserID: "user-1"},
		{GuildID: i.GuildID, ChannelID: "other", UserID: "other"},
	}).Error; err != nil {
		t.Fatal(err)
	}
	m.memoryEnabled = false
	i.Member.Permissions = 0
	run("clear-guild")
	memoryRows(t, m, 4)
	run("forget")
	memoryRows(t, m, 2)
	i.Member.Permissions = discordgo.PermissionManageGuild
	run("clear-guild")
	memoryRows(t, m, 1)
	if err := m.setUserPrivacy("user-1", true); err != nil {
		t.Fatal(err)
	}
	memoryRows(t, m, 0)
}

func TestMemorySourceRevalidation(t *testing.T) {
	for _, change := range []string{"edited", "deleted", "missing history", "offline", "different author", "wrong channel", "wrong guild"} {
		t.Run(change, func(t *testing.T) {
			m, d, i := memorySetup(t)
			allowMemory(t, m, "user-1")
			i.Member.Permissions = discordgo.PermissionManageGuild
			if _, err := m.handleMemory(i, memoryOptions("channel", memoryID)); err != nil {
				t.Fatal(err)
			}
			memoryRows(t, m, 1)
			msg := d.messages[memoryID]
			switch change {
			case "edited":
				now := time.Now()
				msg.EditedTimestamp = &now
			case "deleted":
				delete(d.messages, memoryID)
			case "missing history":
				if err := m.db.Where("message_id = ?", memoryID).Delete(&ChatMessage{}).Error; err != nil {
					t.Fatal(err)
				}
			case "offline":
				d.fail = true
			case "different author":
				msg.Author = &discordgo.User{ID: "someone-else"}
			case "wrong channel":
				msg.ChannelID = "private"
			case "wrong guild":
				msg.GuildID = "other"
			}
			if got := m.recallMemory(i.GuildID, i.ChannelID, nil); got != "" {
				t.Fatalf("unexpected recall after %s: %q", change, got)
			}
			if d.fail {
				memoryRows(t, m, 1)
				d.fail = false
				if m.recallMemory(i.GuildID, i.ChannelID, nil) == "" {
					t.Fatal("transient failure permanently lost the quote")
				}
			} else {
				memoryRows(t, m, 0)
			}
		})
	}
}

func TestMemoryBudgets(t *testing.T) {
	m, d, i := memorySetup(t)
	var history []LLMChatMessage
	for n := range 4 {
		user := fmt.Sprintf("member-%d", n)
		allowMemory(t, m, user)
		msg := *d.messages[memoryID]
		msg.ID, msg.Author = fmt.Sprint(1500000000000000000+int64(n)*1e10), &discordgo.User{ID: user}
		msg.Content = strings.Repeat("\n", 250) + "x" // JSON escaping counts too.
		d.messages[msg.ID] = &msg
		m.addMessageToDatabase(&discordgo.MessageCreate{Message: &msg}, false)
		i.Member.User = msg.Author
		if _, err := m.handleMemory(i, memoryOptions("personal", msg.ID)); err != nil {
			t.Fatal(err)
		}
		history = append(history, LLMChatMessage{UserID: user, Username: user, GuildID: i.GuildID, ChannelID: i.ChannelID})
	}
	d.reads = 0
	got := m.recallMemory(i.GuildID, i.ChannelID, history)
	if d.reads != maxMemorySources || len(got) > maxMemoryBytes || strings.Count(got, `"quote"`) != 2 {
		t.Fatalf("read %d sources, returned %d bytes: %q", d.reads, len(got), got)
	}

	var refs []memoryRef
	for n := range maxGuildMemories - len(history) {
		refs = append(refs, memoryRef{GuildID: i.GuildID, ChannelID: fmt.Sprint(n), UserID: "other", SavedAt: time.Now().Unix()})
	}
	if err := m.db.Create(&refs).Error; err != nil {
		t.Fatal(err)
	}
	i.Member.User = d.messages[memoryID].Author
	allowMemory(t, m, i.Member.User.ID)
	reply, err := m.handleMemory(i, memoryOptions("personal", memoryID))
	if err != nil || !strings.Contains(reply, "voll") {
		t.Fatalf("expected full guild, got %q, %v", reply, err)
	}
	memoryRows(t, m, maxGuildMemories)
}

func TestMemoryRejectsUnsuitableText(t *testing.T) {
	m, d, i := memorySetup(t)
	allowMemory(t, m, "user-1")
	for _, content := range []string{" ", "||secret||", "hello <@1234>", "<#456>", "@everyone", strings.Repeat("ü", 129)} {
		if err := m.db.Model(&ChatMessage{}).Where("message_id = ?", memoryID).Update("message", content).Error; err != nil {
			t.Fatal(err)
		}
		d.messages[memoryID].Content = content
		if _, err := m.handleMemory(i, memoryOptions("personal", memoryID)); err != nil {
			t.Fatal(err)
		}
	}
	if d.reads != 0 {
		t.Fatal("an unsuitable source triggered a Discord request")
	}
	memoryRows(t, m, 0)
}
