package main

// extras.go: gravação completa (17/12/2026).
// Tudo aqui é PASSIVO: só registra o que o WhatsApp já entrega ao dispositivo vinculado.
// Nada marca como lido, nada mostra "online", nada baixa mídia sozinho.
// Envio (resposta citada, reação) só acontece quando o dono confirma pelo MCP.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// ---------------------------------------------------------------------------
// esquema (só acrescenta: nunca apaga nem altera dado existente)
// ---------------------------------------------------------------------------
func migrateExtras(db *sql.DB) error {
	if _, err := db.Exec("PRAGMA busy_timeout = 5000"); err != nil {
		return err
	}
	cols := map[string]string{
		"kind":          "TEXT",    // text, image, location, contact, poll, sticker...
		"quoted_id":     "TEXT",    // id da mensagem respondida
		"quoted_sender": "TEXT",
		"quoted_text":   "TEXT",
		"forwarded":     "INTEGER", // 1 se encaminhada
		"mentions":      "TEXT",    // JSON com os mencionados
		"edited":        "INTEGER", // 1 se foi editada
		"deleted":       "INTEGER", // 1 se apagada para todos
		"push_name":     "TEXT",    // nome que a pessoa usa no WhatsApp
		"extra":         "TEXT",    // JSON: enquete, localização, contato, view once...
		"transcript":    "TEXT",    // transcrição de áudio (feita sob demanda pelo MCP)
	}
	existing := map[string]bool{}
	rows, err := db.Query("PRAGMA table_info(messages)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			existing[name] = true
		}
	}
	rows.Close()
	for col, typ := range cols {
		if !existing[col] {
			if _, err := db.Exec(fmt.Sprintf("ALTER TABLE messages ADD COLUMN %s %s", col, typ)); err != nil {
				return fmt.Errorf("add column %s: %v", col, err)
			}
		}
	}
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS reactions (
			msg_id TEXT, chat_jid TEXT, reactor TEXT, emoji TEXT, timestamp TIMESTAMP,
			PRIMARY KEY (msg_id, chat_jid, reactor));
		CREATE TABLE IF NOT EXISTS edits (
			msg_id TEXT, chat_jid TEXT, old_content TEXT, new_content TEXT, timestamp TIMESTAMP);
		CREATE TABLE IF NOT EXISTS poll_votes (
			poll_id TEXT, chat_jid TEXT, voter TEXT, options TEXT, timestamp TIMESTAMP,
			PRIMARY KEY (poll_id, chat_jid, voter));
		CREATE TABLE IF NOT EXISTS receipts (
			msg_id TEXT, chat_jid TEXT, reader TEXT, type TEXT, timestamp TIMESTAMP,
			PRIMARY KEY (msg_id, chat_jid, reader, type));
		CREATE TABLE IF NOT EXISTS chat_state (
			chat_jid TEXT PRIMARY KEY, last_read TIMESTAMP, marked_unread INTEGER,
			archived INTEGER, muted_until TIMESTAMP, pinned INTEGER, updated TIMESTAMP);
		CREATE TABLE IF NOT EXISTS group_participants (
			group_jid TEXT, user_jid TEXT, phone TEXT, lid TEXT, is_admin INTEGER, updated TIMESTAMP,
			PRIMARY KEY (group_jid, user_jid));
		CREATE TABLE IF NOT EXISTS group_info (
			group_jid TEXT PRIMARY KEY, name TEXT, topic TEXT, owner TEXT, created TIMESTAMP,
			participant_count INTEGER, announce INTEGER, locked INTEGER, updated TIMESTAMP);
		CREATE TABLE IF NOT EXISTS events_log (
			timestamp TIMESTAMP, kind TEXT, chat_jid TEXT, actor TEXT, data TEXT);
		CREATE INDEX IF NOT EXISTS idx_messages_ts ON messages(timestamp);
		CREATE INDEX IF NOT EXISTS idx_messages_chat_ts ON messages(chat_jid, timestamp);
		CREATE INDEX IF NOT EXISTS idx_events_ts ON events_log(timestamp);
	`)
	return err
}

func toJSON(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func logEvent(store *MessageStore, ts time.Time, kind, chat, actor string, data interface{}) {
	if ts.IsZero() {
		ts = time.Now()
	}
	store.db.Exec("INSERT INTO events_log (timestamp, kind, chat_jid, actor, data) VALUES (?,?,?,?,?)",
		ts, kind, chat, actor, toJSON(data))
}

// ---------------------------------------------------------------------------
// leitura completa do conteúdo
// ---------------------------------------------------------------------------

// describeMessage devolve o texto legível, o tipo e um JSON com detalhes,
// cobrindo legendas, localização, contato, enquete, figurinha, botões etc.
func describeMessage(m *waE2E.Message) (content, kind string, extra map[string]interface{}) {
	extra = map[string]interface{}{}
	if m == nil {
		return "", "", extra
	}
	switch {
	case m.GetConversation() != "":
		return m.GetConversation(), "text", extra
	case m.GetExtendedTextMessage() != nil:
		e := m.GetExtendedTextMessage()
		if e.GetMatchedText() != "" {
			extra["link"] = e.GetMatchedText()
			if e.GetTitle() != "" {
				extra["link_title"] = e.GetTitle()
			}
		}
		return e.GetText(), "text", extra
	case m.GetImageMessage() != nil:
		return m.GetImageMessage().GetCaption(), "image", extra
	case m.GetVideoMessage() != nil:
		v := m.GetVideoMessage()
		if v.GetGifPlayback() {
			return v.GetCaption(), "gif", extra
		}
		return v.GetCaption(), "video", extra
	case m.GetDocumentMessage() != nil:
		d := m.GetDocumentMessage()
		extra["file"] = d.GetFileName()
		if d.GetPageCount() > 0 {
			extra["pages"] = d.GetPageCount()
		}
		return d.GetCaption(), "document", extra
	case m.GetAudioMessage() != nil:
		a := m.GetAudioMessage()
		extra["seconds"] = a.GetSeconds()
		if a.GetPTT() {
			return "", "voice", extra
		}
		return "", "audio", extra
	case m.GetStickerMessage() != nil:
		return "[figurinha]", "sticker", extra
	case m.GetLocationMessage() != nil:
		l := m.GetLocationMessage()
		extra["lat"], extra["lng"] = l.GetDegreesLatitude(), l.GetDegreesLongitude()
		txt := fmt.Sprintf("[localização] %s %s https://maps.google.com/?q=%f,%f",
			l.GetName(), l.GetAddress(), l.GetDegreesLatitude(), l.GetDegreesLongitude())
		return strings.Join(strings.Fields(txt), " "), "location", extra
	case m.GetLiveLocationMessage() != nil:
		l := m.GetLiveLocationMessage()
		extra["lat"], extra["lng"] = l.GetDegreesLatitude(), l.GetDegreesLongitude()
		return fmt.Sprintf("[localização em tempo real] %s https://maps.google.com/?q=%f,%f",
			l.GetCaption(), l.GetDegreesLatitude(), l.GetDegreesLongitude()), "live_location", extra
	case m.GetContactMessage() != nil:
		c := m.GetContactMessage()
		extra["vcard"] = c.GetVcard()
		return "[contato] " + c.GetDisplayName() + " " + vcardPhones(c.GetVcard()), "contact", extra
	case m.GetContactsArrayMessage() != nil:
		var names []string
		for _, c := range m.GetContactsArrayMessage().GetContacts() {
			names = append(names, c.GetDisplayName()+" "+vcardPhones(c.GetVcard()))
		}
		return "[contatos] " + strings.Join(names, "; "), "contacts", extra
	case pollOf(m) != nil:
		p := pollOf(m)
		var opts []string
		for _, o := range p.GetOptions() {
			opts = append(opts, o.GetOptionName())
		}
		extra["poll_options"] = opts
		extra["selectable"] = p.GetSelectableOptionsCount()
		return fmt.Sprintf("[enquete] %s: %s", p.GetName(), strings.Join(opts, " | ")), "poll", extra
	case m.GetButtonsResponseMessage() != nil:
		return m.GetButtonsResponseMessage().GetSelectedDisplayText(), "button_reply", extra
	case m.GetListResponseMessage() != nil:
		return m.GetListResponseMessage().GetTitle(), "list_reply", extra
	case m.GetTemplateButtonReplyMessage() != nil:
		return m.GetTemplateButtonReplyMessage().GetSelectedDisplayText(), "button_reply", extra
	case m.GetButtonsMessage() != nil:
		return m.GetButtonsMessage().GetContentText(), "buttons", extra
	case m.GetListMessage() != nil:
		return m.GetListMessage().GetTitle() + " " + m.GetListMessage().GetDescription(), "list", extra
	case m.GetTemplateMessage() != nil:
		t := m.GetTemplateMessage().GetHydratedTemplate()
		return t.GetHydratedContentText(), "template", extra
	case m.GetInteractiveMessage() != nil:
		return m.GetInteractiveMessage().GetBody().GetText(), "interactive", extra
	case m.GetEventMessage() != nil:
		e := m.GetEventMessage()
		return "[evento] " + e.GetName() + " " + e.GetDescription(), "event", extra
	case m.GetGroupInviteMessage() != nil:
		g := m.GetGroupInviteMessage()
		return "[convite para grupo] " + g.GetGroupName(), "group_invite", extra
	case m.GetOrderMessage() != nil:
		return "[pedido] " + m.GetOrderMessage().GetMessage(), "order", extra
	case m.GetProductMessage() != nil:
		p := m.GetProductMessage().GetProduct()
		return "[produto] " + p.GetTitle() + " " + p.GetDescription(), "product", extra
	case m.GetPtvMessage() != nil:
		return m.GetPtvMessage().GetCaption(), "video_note", extra
	case m.GetCall() != nil:
		return "[ligação]", "call", extra
	}
	return "", "", extra
}

func pollOf(m *waE2E.Message) *waE2E.PollCreationMessage {
	if p := m.GetPollCreationMessage(); p != nil {
		return p
	}
	if p := m.GetPollCreationMessageV2(); p != nil {
		return p
	}
	if p := m.GetPollCreationMessageV3(); p != nil {
		return p
	}
	return nil
}

func vcardPhones(v string) string {
	var out []string
	for _, line := range strings.Split(v, "\n") {
		if strings.HasPrefix(strings.ToUpper(line), "TEL") {
			if i := strings.LastIndex(line, ":"); i >= 0 {
				out = append(out, strings.TrimSpace(line[i+1:]))
			}
		}
	}
	return strings.Join(out, ", ")
}

// contextInfo procura o ContextInfo (resposta citada, encaminhada, menções) em qualquer tipo.
func contextInfo(m *waE2E.Message) *waE2E.ContextInfo {
	if m == nil {
		return nil
	}
	candidates := []*waE2E.ContextInfo{
		m.GetExtendedTextMessage().GetContextInfo(),
		m.GetImageMessage().GetContextInfo(),
		m.GetVideoMessage().GetContextInfo(),
		m.GetAudioMessage().GetContextInfo(),
		m.GetDocumentMessage().GetContextInfo(),
		m.GetStickerMessage().GetContextInfo(),
		m.GetLocationMessage().GetContextInfo(),
		m.GetContactMessage().GetContextInfo(),
		m.GetPtvMessage().GetContextInfo(),
	}
	for _, c := range candidates {
		if c != nil {
			return c
		}
	}
	return nil
}

type msgExtras struct {
	Kind, QuotedID, QuotedSender, QuotedText, Mentions, PushName, Extra string
	Forwarded                                                           bool
}

func buildExtras(m *waE2E.Message, kind string, extra map[string]interface{}, pushName string, viewOnce bool) msgExtras {
	x := msgExtras{Kind: kind, PushName: pushName}
	if ci := contextInfo(m); ci != nil {
		x.QuotedID = ci.GetStanzaID()
		x.QuotedSender = strings.Split(ci.GetParticipant(), "@")[0]
		if q := ci.GetQuotedMessage(); q != nil {
			qt, qk, _ := describeMessage(q)
			if qt == "" && qk != "" {
				qt = "[" + qk + "]"
			}
			x.QuotedText = qt
		}
		x.Forwarded = ci.GetIsForwarded()
		if len(ci.GetMentionedJID()) > 0 {
			x.Mentions = toJSON(ci.GetMentionedJID())
		}
	}
	if viewOnce {
		extra["view_once"] = true
	}
	if len(extra) > 0 {
		x.Extra = toJSON(extra)
	}
	return x
}

func (store *MessageStore) StoreExtras(id, chatJID string, x msgExtras) {
	fwd := 0
	if x.Forwarded {
		fwd = 1
	}
	store.db.Exec(`UPDATE messages SET kind=?, quoted_id=NULLIF(?,''), quoted_sender=NULLIF(?,''),
		quoted_text=NULLIF(?,''), forwarded=?, mentions=NULLIF(?,''), push_name=NULLIF(?,''), extra=NULLIF(?,'')
		WHERE id=? AND chat_jid=?`,
		x.Kind, x.QuotedID, x.QuotedSender, x.QuotedText, fwd, x.Mentions, x.PushName, x.Extra, id, chatJID)
}

// ---------------------------------------------------------------------------
// mensagens especiais: reação, edição, apagada, voto de enquete
// ---------------------------------------------------------------------------

// handleSpecial trata o que não é "mensagem nova". Devolve true se tratou.
func handleSpecial(client *whatsmeow.Client, store *MessageStore, evt *events.Message, logger waLog.Logger) bool {
	m := evt.Message
	chat := evt.Info.Chat.String()
	who := evt.Info.Sender.User

	if r := m.GetReactionMessage(); r != nil {
		target := r.GetKey().GetID()
		if r.GetText() == "" {
			store.db.Exec("DELETE FROM reactions WHERE msg_id=? AND chat_jid=? AND reactor=?", target, chat, who)
		} else {
			store.db.Exec("INSERT OR REPLACE INTO reactions VALUES (?,?,?,?,?)", target, chat, who, r.GetText(), evt.Info.Timestamp)
		}
		fmt.Printf("[%s] reação %s de %s em %s\n", evt.Info.Timestamp.Format("15:04:05"), r.GetText(), who, target)
		return true
	}

	if p := m.GetProtocolMessage(); p != nil {
		target := p.GetKey().GetID()
		switch p.GetType() {
		case waE2E.ProtocolMessage_REVOKE:
			store.db.Exec("UPDATE messages SET deleted=1 WHERE id=? AND chat_jid=?", target, chat)
			logEvent(store, evt.Info.Timestamp, "apagada", chat, who, map[string]string{"msg_id": target})
			return true
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			newText, _, _ := describeMessage(p.GetEditedMessage())
			var old sql.NullString
			store.db.QueryRow("SELECT content FROM messages WHERE id=? AND chat_jid=?", target, chat).Scan(&old)
			store.db.Exec("INSERT INTO edits VALUES (?,?,?,?,?)", target, chat, old.String, newText, evt.Info.Timestamp)
			store.db.Exec("UPDATE messages SET content=?, edited=1 WHERE id=? AND chat_jid=?", newText, target, chat)
			return true
		default:
			// ephemeral settings, history sync notifications, etc.: não são conversa
			return true
		}
	}

	if pu := m.GetPollUpdateMessage(); pu != nil {
		pollID := pu.GetPollCreationMessageKey().GetID()
		vote, err := client.DecryptPollVote(context.Background(), evt)
		if err != nil {
			logger.Warnf("não consegui ler voto da enquete %s: %v", pollID, err)
			return true
		}
		// os votos vêm como sha256 do nome da opção: traduzir usando a enquete guardada
		names := map[string]string{}
		var extra sql.NullString
		store.db.QueryRow("SELECT extra FROM messages WHERE id=? AND chat_jid=?", pollID, chat).Scan(&extra)
		var parsed struct {
			Options []string `json:"poll_options"`
		}
		json.Unmarshal([]byte(extra.String), &parsed)
		for _, o := range parsed.Options {
			h := sha256.Sum256([]byte(o))
			names[hex.EncodeToString(h[:])] = o
		}
		var chosen []string
		for _, sel := range vote.GetSelectedOptions() {
			if n, ok := names[hex.EncodeToString(sel)]; ok {
				chosen = append(chosen, n)
			} else {
				chosen = append(chosen, "#"+hex.EncodeToString(sel)[:8])
			}
		}
		store.db.Exec("INSERT OR REPLACE INTO poll_votes VALUES (?,?,?,?,?)", pollID, chat, who, toJSON(chosen), evt.Info.Timestamp)
		return true
	}

	if m.GetSenderKeyDistributionMessage() != nil && m.GetConversation() == "" && m.GetExtendedTextMessage() == nil &&
		m.GetImageMessage() == nil && m.GetVideoMessage() == nil && m.GetAudioMessage() == nil &&
		m.GetDocumentMessage() == nil && m.GetStickerMessage() == nil && pollOf(m) == nil {
		return true // só troca de chave de criptografia
	}
	return false
}

// ---------------------------------------------------------------------------
// outros eventos (todos passivos)
// ---------------------------------------------------------------------------
func handleOtherEvent(client *whatsmeow.Client, store *MessageStore, evt interface{}, logger waLog.Logger) {
	switch v := evt.(type) {
	case *events.Receipt:
		t := string(v.Type)
		if t == "" {
			t = "delivered"
		}
		reader := v.Sender.User
		for _, id := range v.MessageIDs {
			store.db.Exec("INSERT OR IGNORE INTO receipts VALUES (?,?,?,?,?)", id, v.Chat.String(), reader, t, v.Timestamp)
		}
		// recibo de leitura vindo de um aparelho meu = eu li esse chat no celular
		if v.IsFromMe && (v.Type == types.ReceiptTypeRead || v.Type == types.ReceiptTypeReadSelf) {
			store.db.Exec(`INSERT INTO chat_state (chat_jid, last_read, marked_unread, updated) VALUES (?,?,0,?)
				ON CONFLICT(chat_jid) DO UPDATE SET last_read=MAX(COALESCE(last_read,''), excluded.last_read),
				marked_unread=0, updated=excluded.updated`, v.Chat.String(), v.Timestamp, time.Now())
		}
	case *events.MarkChatAsRead:
		read := v.Action.GetRead()
		unread := 0
		if !read {
			unread = 1
		}
		if read {
			store.db.Exec(`INSERT INTO chat_state (chat_jid, last_read, marked_unread, updated) VALUES (?,?,0,?)
				ON CONFLICT(chat_jid) DO UPDATE SET last_read=MAX(COALESCE(last_read,''), excluded.last_read),
				marked_unread=0, updated=excluded.updated`, v.JID.String(), v.Timestamp, time.Now())
		} else {
			store.db.Exec(`INSERT INTO chat_state (chat_jid, marked_unread, updated) VALUES (?,?,?)
				ON CONFLICT(chat_jid) DO UPDATE SET marked_unread=excluded.marked_unread, updated=excluded.updated`,
				v.JID.String(), unread, time.Now())
		}
	case *events.Archive:
		upsertState(store, v.JID.String(), "archived", boolInt(v.Action.GetArchived()))
	case *events.Pin:
		upsertState(store, v.JID.String(), "pinned", boolInt(v.Action.GetPinned()))
	case *events.Mute:
		var until interface{}
		if v.Action.GetMuted() {
			ts := v.Action.GetMuteEndTimestamp()
			if ts <= 0 {
				until = "9999-12-31 00:00:00"
			} else {
				until = time.UnixMilli(ts)
			}
		}
		upsertState(store, v.JID.String(), "muted_until", until)
	case *events.Star:
		logEvent(store, v.Timestamp, "favoritou", v.ChatJID.String(), "", map[string]interface{}{"msg_id": v.MessageID, "star": v.Action.GetStarred()})
	case *events.DeleteForMe:
		store.db.Exec("UPDATE messages SET deleted=2 WHERE id=? AND chat_jid=?", v.MessageID, v.ChatJID.String())
	case *events.GroupInfo:
		data := map[string]interface{}{}
		if v.Name != nil {
			data["nome"] = v.Name.Name
			store.db.Exec("UPDATE chats SET name=? WHERE jid=?", v.Name.Name, v.JID.String())
		}
		if v.Topic != nil {
			data["descricao"] = v.Topic.Topic
		}
		if len(v.Join) > 0 {
			data["entraram"] = jidUsers(v.Join)
			for _, j := range v.Join {
				store.db.Exec("INSERT OR REPLACE INTO group_participants (group_jid, user_jid, is_admin, updated) VALUES (?,?,0,?)",
					v.JID.String(), j.String(), time.Now())
			}
		}
		if len(v.Leave) > 0 {
			data["sairam"] = jidUsers(v.Leave)
			for _, j := range v.Leave {
				store.db.Exec("DELETE FROM group_participants WHERE group_jid=? AND user_jid=?", v.JID.String(), j.String())
			}
		}
		if len(v.Promote) > 0 {
			data["viraram_admin"] = jidUsers(v.Promote)
		}
		if len(v.Demote) > 0 {
			data["deixaram_admin"] = jidUsers(v.Demote)
		}
		actor := ""
		if v.Sender != nil {
			actor = v.Sender.User
		}
		if len(data) > 0 {
			logEvent(store, v.Timestamp, "grupo", v.JID.String(), actor, data)
		}
	case *events.JoinedGroup:
		saveGroup(store, &v.GroupInfo)
		logEvent(store, time.Now(), "entrei_no_grupo", v.JID.String(), "", map[string]string{"nome": v.Name})
	case *events.CallOffer:
		logEvent(store, v.Timestamp, "ligacao", v.From.String(), v.CallCreator.User, map[string]string{"call_id": v.CallID, "grupo": v.GroupJID.String()})
	case *events.CallOfferNotice:
		logEvent(store, v.Timestamp, "ligacao", v.From.String(), v.CallCreator.User, map[string]string{"call_id": v.CallID, "media": v.Media, "tipo": v.Type})
	case *events.CallTerminate:
		logEvent(store, v.Timestamp, "ligacao_fim", v.From.String(), v.CallCreator.User, map[string]string{"call_id": v.CallID, "motivo": v.Reason})
	case *events.Picture:
		logEvent(store, v.Timestamp, "foto_perfil", v.JID.String(), v.Author.User, map[string]bool{"removida": v.Remove})
	case *events.UserAbout:
		logEvent(store, v.Timestamp, "recado", v.JID.String(), v.JID.User, map[string]string{"recado": v.Status})
	case *events.PushName:
		logEvent(store, time.Now(), "nome_whatsapp", v.JID.String(), v.JID.User, map[string]string{"antes": v.OldPushName, "agora": v.NewPushName})
	case *events.Connected:
		go syncGroups(client, store, logger)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func jidUsers(js []types.JID) []string {
	out := make([]string, 0, len(js))
	for _, j := range js {
		out = append(out, j.User)
	}
	return out
}

func upsertState(store *MessageStore, chat, col string, val interface{}) {
	store.db.Exec(fmt.Sprintf(`INSERT INTO chat_state (chat_jid, %s, updated) VALUES (?,?,?)
		ON CONFLICT(chat_jid) DO UPDATE SET %s=excluded.%s, updated=excluded.updated`, col, col, col),
		chat, val, time.Now())
}

func saveGroup(store *MessageStore, g *types.GroupInfo) {
	gj := g.JID.String()
	store.db.Exec(`INSERT OR REPLACE INTO group_info VALUES (?,?,?,?,?,?,?,?,?)`,
		gj, g.Name, g.Topic, g.OwnerJID.User, g.GroupCreated, len(g.Participants),
		boolInt(g.IsAnnounce), boolInt(g.IsLocked), time.Now())
	if g.Name != "" {
		store.db.Exec("UPDATE chats SET name=? WHERE jid=?", g.Name, gj)
	}
	store.db.Exec("DELETE FROM group_participants WHERE group_jid=?", gj)
	for _, p := range g.Participants {
		store.db.Exec("INSERT OR REPLACE INTO group_participants VALUES (?,?,?,?,?,?)",
			gj, p.JID.String(), p.PhoneNumber.User, p.LID.User, boolInt(p.IsAdmin || p.IsSuperAdmin), time.Now())
	}
}

// syncGroups: UMA consulta ao conectar (a mesma que o app faz ao abrir), para ter
// nomes, descrição e participantes de todos os grupos.
func syncGroups(client *whatsmeow.Client, store *MessageStore, logger waLog.Logger) {
	time.Sleep(10 * time.Second)
	groups, err := client.GetJoinedGroups(context.Background())
	if err != nil {
		logger.Warnf("não consegui listar grupos: %v", err)
		return
	}
	for _, g := range groups {
		saveGroup(store, g)
	}
	fmt.Printf("Grupos sincronizados: %d\n", len(groups))
}

// ---------------------------------------------------------------------------
// novos endpoints REST
// ---------------------------------------------------------------------------
type replyRequest struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	QuotedID  string `json:"quoted_id"`
	Emoji     string `json:"emoji"`
}

func registerExtraEndpoints(client *whatsmeow.Client, store *MessageStore) {
	// resposta citada: {recipient (chat jid), message, quoted_id}
	http.HandleFunc("/api/send_reply", func(w http.ResponseWriter, r *http.Request) {
		var req replyRequest
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil || req.Recipient == "" || req.QuotedID == "" {
			http.Error(w, "POST {recipient, message, quoted_id}", http.StatusBadRequest)
			return
		}
		ok, msg := sendReply(client, store, req)
		writeJSON(w, ok, msg)
	})
	// reação: {recipient (chat jid), quoted_id, emoji} (emoji vazio remove)
	http.HandleFunc("/api/react", func(w http.ResponseWriter, r *http.Request) {
		var req replyRequest
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&req) != nil || req.Recipient == "" || req.QuotedID == "" {
			http.Error(w, "POST {recipient, quoted_id, emoji}", http.StatusBadRequest)
			return
		}
		ok, msg := sendReaction(client, store, req)
		writeJSON(w, ok, msg)
	})
	// info de grupo ao vivo: ?jid=...@g.us (uma consulta, sob demanda)
	http.HandleFunc("/api/group_info", func(w http.ResponseWriter, r *http.Request) {
		jid, err := types.ParseJID(r.URL.Query().Get("jid"))
		if err != nil || jid.Server != types.GroupServer {
			http.Error(w, "jid de grupo inválido", http.StatusBadRequest)
			return
		}
		g, err := client.GetGroupInfo(context.Background(), jid)
		if err != nil {
			writeJSON(w, false, err.Error())
			return
		}
		saveGroup(store, g)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "name": g.Name, "topic": g.Topic,
			"participants": len(g.Participants), "created": g.GroupCreated})
	})
}

func writeJSON(w http.ResponseWriter, ok bool, msg string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"success": ok, "message": msg})
}

// quotedTarget acha a mensagem citada no banco: remetente e texto
func quotedTarget(store *MessageStore, chat, id string) (sender string, fromMe bool, content string, err error) {
	err = store.db.QueryRow("SELECT sender, is_from_me, COALESCE(content,'') FROM messages WHERE id=? AND chat_jid=?",
		id, chat).Scan(&sender, &fromMe, &content)
	return
}

func senderJID(client *whatsmeow.Client, chat types.JID, sender string, fromMe bool) types.JID {
	if fromMe {
		return client.Store.ID.ToNonAD()
	}
	if chat.Server != types.GroupServer {
		return chat
	}
	server := types.DefaultUserServer
	if len(sender) >= 14 && !strings.HasPrefix(sender, "55") { // LIDs são longos e não são telefone
		server = types.HiddenUserServer
	}
	return types.NewJID(sender, server)
}

func sendReply(client *whatsmeow.Client, store *MessageStore, req replyRequest) (bool, string) {
	chat, err := types.ParseJID(req.Recipient)
	if err != nil {
		return false, "recipient precisa ser o JID do chat"
	}
	sender, fromMe, content, err := quotedTarget(store, chat.String(), req.QuotedID)
	if err != nil {
		return false, "mensagem citada não encontrada neste chat"
	}
	sj := senderJID(client, chat, sender, fromMe)
	msg := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String(req.Message),
		ContextInfo: &waE2E.ContextInfo{
			StanzaID:      proto.String(req.QuotedID),
			Participant:   proto.String(sj.String()),
			QuotedMessage: &waE2E.Message{Conversation: proto.String(content)},
		},
	}}
	resp, err := client.SendMessage(context.Background(), chat, msg)
	if err != nil {
		return false, err.Error()
	}
	return true, "resposta enviada (id " + resp.ID + ")"
}

func sendReaction(client *whatsmeow.Client, store *MessageStore, req replyRequest) (bool, string) {
	chat, err := types.ParseJID(req.Recipient)
	if err != nil {
		return false, "recipient precisa ser o JID do chat"
	}
	sender, fromMe, _, err := quotedTarget(store, chat.String(), req.QuotedID)
	if err != nil {
		return false, "mensagem não encontrada neste chat"
	}
	msg := client.BuildReaction(chat, senderJID(client, chat, sender, fromMe), req.QuotedID, req.Emoji)
	if _, err := client.SendMessage(context.Background(), chat, msg); err != nil {
		return false, err.Error()
	}
	return true, "reação enviada"
}
