package telegram

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/muty/nexus/internal/connector"
	"github.com/muty/nexus/internal/model"
	"github.com/muty/nexus/internal/pipeline/extractor"
)

// msgSourceIDFormat is the printf template for the per-message source ID
// in the shape "<chatID>:<msgID>:msg". Used both when emitting the
// message doc and when building reply-to pointers, so any change to the
// shape needs to happen in exactly one place.
const msgSourceIDFormat = "%s:%d:msg"

// Conversation windowing constants. We group consecutive messages from the
// same chat into "conversation windows" before emitting them as documents,
// which gives the embedder enough context to produce meaningful vectors and
// avoids the noise-hub problem caused by indexing thousands of one-line chat
// messages individually.
const (
	// conversationWindowGap is the time gap between two messages that triggers
	// a new window. Messages within this window are grouped together.
	conversationWindowGap = 30 * time.Minute

	// conversationWindowMaxChars caps the size of a window so an active chat
	// doesn't produce one giant 50KB document. When a window reaches this many
	// characters, the next message starts a new window even if it's within
	// the time gap.
	conversationWindowMaxChars = 2000

	// maxMediaDownloadBytes caps how large a media file we will download and
	// buffer in memory. Telegram files go up to ~2-4 GB; the live downloader
	// streams the whole file into a bytes.Buffer, so an unbounded download of a
	// shared movie can OOM-kill the single-container deploy (and crash-loop the
	// sync, since the cursor can't advance past the message). Files whose
	// advertised size exceeds this are indexed as a metadata-only stub instead.
	maxMediaDownloadBytes = 100 << 20 // 100 MiB
)

// messageRecord is a temporary representation of a Telegram message used
// during the windowing pass before producing model.Documents. Carries
// the fields needed to attribute each message to a sender in both
// group chats (via FromID) and DMs (via Out + dmPeerID context), so
// window docs can emit per-line sender metadata matching what the
// per-message docs emit.
type messageRecord struct {
	ID     int
	Text   string
	Date   time.Time
	FromID tg.PeerClass
	Out    bool
}

// AvatarSourceID returns the binary-cache source ID used to store a
// Telegram user's profile photo. Kept as a package-level helper so the
// HTTP avatar endpoint can read the same key without cross-package
// coupling on the connector.
func AvatarSourceID(userID int64) string {
	return fmt.Sprintf("avatars:%d", userID)
}

// telegramAPI abstracts the Telegram API calls for testability.
type telegramAPI interface {
	MessagesGetDialogs(ctx context.Context, req *tg.MessagesGetDialogsRequest) (tg.MessagesDialogsClass, error)
	MessagesGetHistory(ctx context.Context, req *tg.MessagesGetHistoryRequest) (tg.MessagesMessagesClass, error)
}

// mediaDownloader downloads the bytes for a Telegram file location.
// Abstracted so tests can bypass the live MTProto client.
type mediaDownloader interface {
	Download(ctx context.Context, loc tg.InputFileLocationClass) ([]byte, error)
}

// liveMediaDownloader is the production mediaDownloader backed by a
// live *telegram.Client (via its Download/Stream helpers).
type liveMediaDownloader struct {
	client *telegram.Client
}

func (l liveMediaDownloader) Download(ctx context.Context, loc tg.InputFileLocationClass) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := l.client.Download(loc).Stream(ctx, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func init() {
	connector.Register("telegram", func() connector.Connector {
		return &Connector{}
	})
}

// Connector fetches messages from Telegram chats via the MTProto User API.
//
// Deletion sync: this connector permanently opts out by never emitting
// FetchItem.SourceID items. MTProto doesn't expose a reliable "list all
// message IDs in a chat" signal — message deletions aren't surfaced via
// incremental updates and full history re-enumeration would defeat the
// purpose of incremental sync. Telegram docs are only removed from the
// index by a full reindex.
type Connector struct {
	name        string
	apiID       int
	apiHash     string
	phone       string
	chatFilter  []string
	syncSince   time.Time
	session     *DBSessionStorage
	extractor   *extractor.Registry
	binaryStore connector.BinaryStoreAPI
	cacheConfig connector.CacheConfig
}

func (c *Connector) Type() string { return "telegram" }
func (c *Connector) Name() string { return c.name }

// SetExtractor sets the content extractor used for downloaded media
// (e.g. PDF documents, text files attached to chat messages).
func (c *Connector) SetExtractor(ext *extractor.Registry) {
	c.extractor = ext
}

// SetBinaryStore wires the binary content cache plus the resolved
// per-connector cache policy. Implements connector.BinaryStoreSetter.
// Telegram runs in eager mode by default: media bytes are written
// during Fetch because Telegram file references expire and lazy
// refetch isn't viable.
func (c *Connector) SetBinaryStore(store connector.BinaryStoreAPI, cfg connector.CacheConfig) {
	c.binaryStore = store
	c.cacheConfig = cfg
}

func (c *Connector) Configure(cfg connector.Config) error {
	name, _ := cfg["name"].(string)
	if name == "" {
		name = "telegram"
	}
	c.name = name

	// api_id can come as string or number from JSON
	switch v := cfg["api_id"].(type) {
	case string:
		id, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("telegram: invalid api_id: %w", err)
		}
		c.apiID = id
	case float64:
		c.apiID = int(v)
	default:
		return fmt.Errorf("telegram: api_id is required")
	}

	apiHash, _ := cfg["api_hash"].(string)
	if apiHash == "" {
		return fmt.Errorf("telegram: api_hash is required")
	}
	c.apiHash = apiHash

	phone, _ := cfg["phone"].(string)
	if phone == "" {
		return fmt.Errorf("telegram: phone is required")
	}
	c.phone = phone

	if filter, _ := cfg["chat_filter"].(string); filter != "" {
		for _, f := range strings.Split(filter, ",") {
			f = strings.TrimSpace(f)
			if f != "" {
				c.chatFilter = append(c.chatFilter, f)
			}
		}
	}

	c.syncSince = connector.ComputeSyncSince(cfg)

	return nil
}

// SetSession sets the session storage (called by the auth flow handler).
func (c *Connector) SetSession(s *DBSessionStorage) {
	c.session = s
}

// Session returns the current session storage.
func (c *Connector) Session() *DBSessionStorage {
	return c.session
}

func (c *Connector) Validate() error {
	if c.apiID == 0 || c.apiHash == "" || c.phone == "" {
		return fmt.Errorf("telegram: api_id, api_hash, and phone are required")
	}
	return nil
}

// Fetch streams Telegram messages chat-by-chat. For each chat the
// connector collects the full history up to the cursor's sinceDate
// bound, builds conversation windows, and emits the window docs plus
// the per-message canonical (Hidden) docs before moving to the next
// chat. Per-chat memory is bounded by that chat's active history —
// fine for Telegram's typical scale (low thousands of messages per
// chat); the whole-account scan is not buffered.
//
// A Checkpoint is emitted at the end of every chat so cancellation
// mid-account loses at most one chat's worth of in-flight work.
func (c *Connector) Fetch(ctx context.Context, cursor *model.SyncCursor) (<-chan model.FetchItem, <-chan error) {
	items := make(chan model.FetchItem)
	errs := make(chan error, 1)

	go func() {
		defer close(items)
		defer close(errs)

		if err := c.streamFetch(ctx, cursor, items); err != nil {
			errs <- err
		}
	}()

	return items, errs
}

// streamFetch is the goroutine body of Fetch — wraps the Telegram
// client.Run boundary so the API/downloader pair can be built once per
// sync.
func (c *Connector) streamFetch(ctx context.Context, cursor *model.SyncCursor, items chan<- model.FetchItem) error {
	if c.session == nil || !c.session.HasSession(ctx) {
		return fmt.Errorf("telegram: not authenticated, please connect via the UI first")
	}

	client := telegram.NewClient(c.apiID, c.apiHash, telegram.Options{
		SessionStorage: c.session,
	})

	var runErr error
	err := client.Run(ctx, func(ctx context.Context) error {
		// Resolve the authenticated user's own ID once per sync.
		// Used to attribute DM messages where m.Out=true but m.FromID
		// is nil (Telegram commonly omits FromID in private chats
		// since the sender is implicit).
		var selfID int64
		if self, err := client.Self(ctx); err == nil && self != nil {
			selfID = self.ID
			c.ensureAvatarCached(ctx, liveMediaDownloader{client: client}, self)
		}
		runErr = c.streamWithAPI(ctx, client.API(), liveMediaDownloader{client: client}, cursor, selfID, items)
		return runErr
	})
	if err != nil && runErr == nil {
		return fmt.Errorf("telegram: client run: %w", err)
	}
	return runErr
}

// streamWithAPI implements the chat-by-chat streaming loop. sinceDate
// bounds how far back each chat is paginated. The connector always
// persists a cursor with last_message_date = now so the next run
// advances its upper bound (the delta is handled implicitly via
// sinceDate, not via per-message cursors).
func (c *Connector) streamWithAPI(ctx context.Context, api telegramAPI, dl mediaDownloader, cursor *model.SyncCursor, selfID int64, items chan<- model.FetchItem) error {
	sinceDate := c.resolveSinceDate(cursor)
	chats, users, err := fetchAllDialogs(ctx, api)
	if err != nil {
		return fmt.Errorf("get dialogs: %w", err)
	}
	userMap := buildUserMap(users)

	now := time.Now()
	cursorTemplate := func() *model.SyncCursor {
		return &model.SyncCursor{
			CursorData: map[string]any{
				"last_message_date": float64(now.Unix()),
			},
			LastSync:   now,
			LastStatus: "success",
		}
	}
	// Running total accumulated across chats. Each chat bumps
	// it by its expected emission count (windows + per-message
	// canonicals + approximate media) and emits an
	// EstimatedTotal so the pipeline has a real denominator.
	var totalEstimate int64

	// failed tracks whether any individual chat errored. A per-chat failure
	// is best-effort (we keep indexing the others), but it must NOT let the
	// global cursor advance to `now` — the failed chat's delta (messages
	// between the old sinceDate and now) would then fall below next run's
	// lower bound and be lost forever. So the cursor advances only when the
	// whole run succeeded; otherwise next run retries from the same sinceDate
	// (re-fetching is idempotent — same SourceIDs overwrite).
	var failed bool

	if err := c.streamGroupChats(ctx, api, dl, chats, userMap, selfID, sinceDate, &totalEstimate, &failed, items); err != nil {
		return err
	}
	if err := c.streamPrivateChats(ctx, api, dl, users, userMap, selfID, sinceDate, &totalEstimate, &failed, items); err != nil {
		return err
	}
	if !failed {
		_ = emitItem(ctx, items, model.FetchItem{Checkpoint: cursorTemplate()})
	}
	// Clear the scope at end-of-run so later progress frames
	// don't leave the last chat name lingering in the UI.
	empty := ""
	_ = emitItem(ctx, items, model.FetchItem{Scope: &empty})
	return nil
}

// resolveSinceDate picks the lower-bound epoch seconds for history
// pagination. The persisted cursor's last_message_date wins when
// present; otherwise the connector's syncSince cutoff applies; zero
// means "no bound, paginate all history" (first run of a fresh
// connector with no syncSince).
func (c *Connector) resolveSinceDate(cursor *model.SyncCursor) int {
	if cursor != nil {
		if ts, ok := cursor.CursorData["last_message_date"].(float64); ok {
			return int(ts)
		}
	}
	if !c.syncSince.IsZero() {
		return int(c.syncSince.Unix())
	}
	return 0
}

// streamGroupChats emits docs for every group chat / channel in
// the dialog roster. dmPeerID=0 because the sender is always
// explicit via m.FromID in multi-user rooms.
func (c *Connector) streamGroupChats(ctx context.Context, api telegramAPI, dl mediaDownloader, chats []tg.ChatClass, userMap map[int64]*tg.User, selfID int64, sinceDate int, totalEstimate *int64, failed *bool, items chan<- model.FetchItem) error {
	for _, chat := range chats {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		chatName := chatTitle(chat)
		chatID := chatIdentifier(chat)
		if !c.matchesChatFilter(chatName, chatID) {
			continue
		}
		inputPeer := chatToInputPeer(chat)
		if inputPeer == nil {
			continue
		}
		scope := chatName
		if !emitItem(ctx, items, model.FetchItem{Scope: &scope}) {
			return ctx.Err()
		}
		if err := c.streamChat(ctx, api, dl, inputPeer, chatName, chatID, userMap, selfID, 0, sinceDate, totalEstimate, items); err != nil {
			// A flood limit applies to the RPC method, not just this chat.
			// Stop rather than issuing the same method for another peer.
			if _, flood := tgerr.AsFloodWait(err); flood || ctx.Err() != nil {
				return err
			}
			// Best-effort: one chat's pagination failing shouldn't halt
			// the whole sync, but it must block the cursor from advancing
			// so this chat's delta is retried next run. Surface the error
			// through the stream so it's logged and counted in the
			// SyncReport instead of vanishing into a clean-success run.
			*failed = true
			emitItem(ctx, items, model.FetchItem{Err: fmt.Errorf("telegram: chat %q (%s): %w", chatName, chatID, err)})
			continue
		}
	}
	return nil
}

// streamPrivateChats emits docs for every DM peer in the dialog
// roster. We pass u.ID as dmPeerID because every message is
// between two knowable users — that lets makeMessageDoc attribute
// m.Out=false messages to the peer when FromID is nil (the common
// case in Telegram DMs).
func (c *Connector) streamPrivateChats(ctx context.Context, api telegramAPI, dl mediaDownloader, users []tg.UserClass, userMap map[int64]*tg.User, selfID int64, sinceDate int, totalEstimate *int64, failed *bool, items chan<- model.FetchItem) error {
	for _, user := range users {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		u, ok := user.(*tg.User)
		if !ok || u.Bot || u.Self {
			continue
		}
		chatName := userDisplayName(u)
		chatID := strconv.FormatInt(u.ID, 10)
		if !c.matchesChatFilter(chatName, chatID) {
			continue
		}
		c.ensureAvatarCached(ctx, dl, u)
		inputPeer := &tg.InputPeerUser{UserID: u.ID, AccessHash: u.AccessHash}
		scope := chatName
		if !emitItem(ctx, items, model.FetchItem{Scope: &scope}) {
			return ctx.Err()
		}
		if err := c.streamChat(ctx, api, dl, inputPeer, chatName, chatID, userMap, selfID, u.ID, sinceDate, totalEstimate, items); err != nil {
			if _, flood := tgerr.AsFloodWait(err); flood || ctx.Err() != nil {
				return err
			}
			// Best-effort per chat; block the cursor so this DM's delta
			// is retried next run (see streamWithAPI). Surface the error
			// through the stream so it's logged and counted in the
			// SyncReport instead of a silent clean-success run.
			*failed = true
			emitItem(ctx, items, model.FetchItem{Err: fmt.Errorf("telegram: chat %q (%s): %w", chatName, chatID, err)})
			continue
		}
	}
	return nil
}

// dialogRoster extracts the chats + users slices from whichever
// MessagesDialogsClass shape the server returned.
func dialogRoster(dialogs tg.MessagesDialogsClass) ([]tg.ChatClass, []tg.UserClass) {
	switch d := dialogs.(type) {
	case *tg.MessagesDialogs:
		return d.Chats, d.Users
	case *tg.MessagesDialogsSlice:
		return d.Chats, d.Users
	default:
		return nil, nil
	}
}

// dialogPageLimit is Telegram's per-request cap for MessagesGetDialogs.
const dialogPageLimit = 100

// fetchAllDialogs paginates MessagesGetDialogs and merges chats/users across
// pages. Telegram caps each request at ~100 dialogs ordered by recent activity,
// so an account with more than that would otherwise silently miss everything
// past the first page (and which chats are covered would drift with activity).
// Termination is by response shape — only *MessagesDialogsSlice means "there
// may be more"; a complete *MessagesDialogs (or NotModified) ends it — plus a
// non-advancing-offset guard so a misbehaving server can't spin forever.
func fetchAllDialogs(ctx context.Context, api telegramAPI) ([]tg.ChatClass, []tg.UserClass, error) {
	var (
		allChats   []tg.ChatClass
		allUsers   []tg.UserClass
		offsetDate int
		offsetID   int
		offsetPeer tg.InputPeerClass = &tg.InputPeerEmpty{}
	)
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		req := &tg.MessagesGetDialogsRequest{
			OffsetDate: offsetDate,
			OffsetID:   offsetID,
			OffsetPeer: offsetPeer,
			Limit:      dialogPageLimit,
		}
		dialogs, err := retryFloodWait(ctx, func() (tg.MessagesDialogsClass, error) {
			return api.MessagesGetDialogs(ctx, req)
		})
		if err != nil {
			return nil, nil, err
		}
		chats, users := dialogRoster(dialogs)
		allChats = append(allChats, chats...)
		allUsers = append(allUsers, users...)

		slice, ok := dialogs.(*tg.MessagesDialogsSlice)
		if !ok {
			break // complete response — no more pages.
		}
		nDate, nID, nPeer, ok := nextDialogOffset(slice)
		if !ok {
			break
		}
		if nID == offsetID && inputPeerKey(nPeer) == inputPeerKey(offsetPeer) {
			break // offset didn't advance — stop rather than loop forever.
		}
		offsetDate, offsetID, offsetPeer = nDate, nID, nPeer
	}
	return dedupeChats(allChats), dedupeUsers(allUsers), nil
}

// nextDialogOffset derives the pagination offset for the next page from the
// last dialog of a slice: its top message id, that message's date, and an input
// peer (with AccessHash) resolved from the page's chats/users.
func nextDialogOffset(slice *tg.MessagesDialogsSlice) (date, id int, peer tg.InputPeerClass, ok bool) {
	if len(slice.Dialogs) == 0 {
		return 0, 0, nil, false
	}
	last, ok := slice.Dialogs[len(slice.Dialogs)-1].(*tg.Dialog)
	if !ok {
		return 0, 0, nil, false
	}
	id = last.TopMessage
	for _, msg := range slice.Messages {
		if m, ok := msg.(*tg.Message); ok && m.ID == id {
			date = m.Date
			break
		}
	}
	peer = resolveOffsetPeer(last.Peer, slice.Chats, slice.Users)
	if peer == nil {
		return 0, 0, nil, false
	}
	return date, id, peer, true
}

// resolveOffsetPeer builds an InputPeer for a dialog's peer, resolving the
// AccessHash from the page's chats/users where the peer kind requires one.
func resolveOffsetPeer(p tg.PeerClass, chats []tg.ChatClass, users []tg.UserClass) tg.InputPeerClass {
	switch v := p.(type) {
	case *tg.PeerChat:
		return &tg.InputPeerChat{ChatID: v.ChatID}
	case *tg.PeerUser:
		for _, u := range users {
			if usr, ok := u.(*tg.User); ok && usr.ID == v.UserID {
				return &tg.InputPeerUser{UserID: usr.ID, AccessHash: usr.AccessHash}
			}
		}
	case *tg.PeerChannel:
		for _, c := range chats {
			if ch, ok := c.(*tg.Channel); ok && ch.ID == v.ChannelID {
				return &tg.InputPeerChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash}
			}
		}
	}
	return nil
}

// inputPeerKey returns a stable identity string for an InputPeer, used to
// detect a non-advancing pagination offset.
func inputPeerKey(p tg.InputPeerClass) string {
	switch v := p.(type) {
	case *tg.InputPeerUser:
		return "u" + strconv.FormatInt(v.UserID, 10)
	case *tg.InputPeerChat:
		return "c" + strconv.FormatInt(v.ChatID, 10)
	case *tg.InputPeerChannel:
		return "ch" + strconv.FormatInt(v.ChannelID, 10)
	case *tg.InputPeerEmpty:
		return "empty"
	default:
		return "?"
	}
}

// dedupeChats removes chats that appear on more than one dialog page (boundary
// overlap), preserving first-seen order.
func dedupeChats(chats []tg.ChatClass) []tg.ChatClass {
	seen := make(map[string]struct{}, len(chats))
	out := make([]tg.ChatClass, 0, len(chats))
	for _, c := range chats {
		k := chatIdentifier(c)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, c)
	}
	return out
}

// dedupeUsers removes duplicate *tg.User entries by ID across pages, preserving
// first-seen order. Non-*tg.User entries are kept as-is.
func dedupeUsers(users []tg.UserClass) []tg.UserClass {
	seen := make(map[int64]struct{}, len(users))
	out := make([]tg.UserClass, 0, len(users))
	for _, u := range users {
		usr, ok := u.(*tg.User)
		if !ok {
			out = append(out, u)
			continue
		}
		if _, dup := seen[usr.ID]; dup {
			continue
		}
		seen[usr.ID] = struct{}{}
		out = append(out, u)
	}
	return out
}

// streamChat paginates one chat's history, builds conversation
// windows, and emits the window doc + per-message canonical docs +
// optional media docs to items. Memory is bounded by one chat's
// active history — the whole-account sync never buffers across chats.
//
// After history collection the connector announces an EstimatedTotal
// accounting for BOTH document kinds it emits (windows + per-message
// canonicals + downloadable media) so the progress bar reflects real
// work rather than treating per-message docs as a surprise bonus
// that spikes the counter past 100%.
func (c *Connector) streamChat(ctx context.Context, api telegramAPI, dl mediaDownloader, inputPeer tg.InputPeerClass, chatName, chatID string, userMap map[int64]*tg.User, selfID, dmPeerID int64, sinceDate int, totalEstimate *int64, items chan<- model.FetchItem) error {
	records, allMessages, err := c.collectChatHistory(ctx, api, inputPeer, userMap, sinceDate)
	if err != nil {
		return err
	}

	windowDocs, msgIDToWindow := c.windowMessages(records, chatName, chatID, userMap, selfID, dmPeerID)

	// Upper-bound the chat's emission count. `estimateChatDocs`
	// counts windows, emittable per-message canonicals, and any
	// media that looks downloadable — matching the dual-emission
	// rules inside emitMessageDocs/mediaToDocument. Overcount is
	// preferable to undercount: the pipeline's per-flush progress
	// still visibly ticks, and the UI won't sit pinned at 100%.
	if chatEstimate := estimateChatDocs(windowDocs, allMessages); chatEstimate > 0 {
		*totalEstimate += chatEstimate
		est := *totalEstimate
		if !emitItem(ctx, items, model.FetchItem{EstimatedTotal: &est}) {
			return ctx.Err()
		}
	}

	for i := range windowDocs {
		if !emitItem(ctx, items, model.FetchItem{Doc: &windowDocs[i]}) {
			return ctx.Err()
		}
	}

	for _, m := range allMessages {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := c.emitMessageDocs(ctx, dl, m, chatName, chatID, msgIDToWindow, userMap, selfID, dmPeerID, items); err != nil {
			return err
		}
	}
	return nil
}

// estimateChatDocs returns the expected emission count for a single
// chat: one per window, plus one per message that carries text or
// media (the per-message canonical doc), plus one per message that
// has downloadable media (the sibling media doc). The media count
// is approximate — mediaLocation filters a few shapes out at emit
// time — but the small overshoot is fine: better a progress bar
// that creeps toward the end than one that pins at 100% early.
func estimateChatDocs(windowDocs []model.Document, allMessages []*tg.Message) int64 {
	total := int64(len(windowDocs))
	for _, m := range allMessages {
		if m.Message != "" || m.Media != nil {
			total++
		}
		if m.Media != nil {
			total++
		}
	}
	return total
}

// emitMessageDocs sends the canonical per-message doc (and optional
// media doc) for a single Telegram message. Skips shell messages that
// carry neither text nor media so the chat browser isn't polluted.
func (c *Connector) emitMessageDocs(ctx context.Context, dl mediaDownloader, m *tg.Message, chatName, chatID string, msgIDToWindow map[int]string, userMap map[int64]*tg.User, selfID, dmPeerID int64, items chan<- model.FetchItem) error {
	if m.Message == "" && m.Media == nil {
		return nil
	}
	if senderID := resolveSenderID(m, selfID, dmPeerID); senderID != 0 {
		if user, known := userMap[senderID]; known {
			c.ensureAvatarCached(ctx, dl, user)
		}
	}
	msgDoc := c.makeMessageDoc(m, chatName, chatID, msgIDToWindow[m.ID], userMap, selfID, dmPeerID)
	if m.Media != nil {
		if mediaDoc, ok := c.mediaToDocument(ctx, dl, m, chatName, chatID); ok {
			attachMediaMetadata(&msgDoc, mediaDoc)
			if !emitItem(ctx, items, model.FetchItem{Doc: &mediaDoc}) {
				return ctx.Err()
			}
		}
	}
	if !emitItem(ctx, items, model.FetchItem{Doc: &msgDoc}) {
		return ctx.Err()
	}
	return nil
}

// emitItem sends item on items, respecting context cancellation.
// Returns false when the context was cancelled before the send could
// complete. Shared helper across chat-streaming paths so cancellation
// semantics stay uniform.
func emitItem(ctx context.Context, items chan<- model.FetchItem, item model.FetchItem) bool {
	select {
	case items <- item:
		return true
	case <-ctx.Done():
		return false
	}
}

// collectChatHistory paginates through MessagesGetHistory for a single peer,
// merging user maps as it goes, and returns the per-message text records used
// for conversation windowing alongside the full list of tg.Message values the
// caller uses to emit per-message and media documents. Honors sinceDate to
// short-circuit when older history is reached.
func (c *Connector) collectChatHistory(ctx context.Context, api telegramAPI, inputPeer tg.InputPeerClass, userMap map[int64]*tg.User, sinceDate int) ([]messageRecord, []*tg.Message, error) {
	var records []messageRecord
	var allMessages []*tg.Message

	req := &tg.MessagesGetHistoryRequest{Peer: inputPeer, Limit: 100}

	for {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		result, err := retryFloodWait(ctx, func() (tg.MessagesMessagesClass, error) {
			return api.MessagesGetHistory(ctx, req)
		})
		if err != nil {
			return nil, nil, err
		}

		// GetHistory responses carry users for forwarded messages, reply
		// targets, and participants. Merge them into the shared map so
		// sender lookup works even for users not in the top-level dialog
		// list.
		mergeHistoryUsers(userMap, result)

		messages := extractMessages(result)
		if len(messages) == 0 {
			break
		}

		stop := appendHistoryPage(&records, &allMessages, messages, sinceDate)
		if stop {
			break
		}
		if !advanceHistoryCursor(req, messages) {
			break
		}
		if len(messages) < 100 {
			break // no more messages
		}
	}
	return records, allMessages, nil
}

// mergeHistoryUsers folds users referenced by a GetHistory response into
// the caller's userMap, without clobbering existing entries.
func mergeHistoryUsers(userMap map[int64]*tg.User, result tg.MessagesMessagesClass) {
	for id, u := range buildUserMap(extractHistoryUsers(result)) {
		if _, exists := userMap[id]; !exists {
			userMap[id] = u
		}
	}
}

// appendHistoryPage appends a page of messages into records/allMessages.
// Returns true when sinceDate was reached (caller should stop paginating).
func appendHistoryPage(records *[]messageRecord, allMessages *[]*tg.Message, messages []tg.MessageClass, sinceDate int) bool {
	for _, msg := range messages {
		m, ok := msg.(*tg.Message)
		if !ok {
			continue
		}
		// Skip messages older than sinceDate. Applies before both text and
		// media handling so we don't re-download media already cached from
		// previous syncs.
		if sinceDate > 0 && m.Date < sinceDate {
			return true
		}
		*allMessages = append(*allMessages, m)
		if m.Message != "" {
			*records = append(*records, messageRecord{
				ID:     m.ID,
				Text:   m.Message,
				Date:   time.Unix(int64(m.Date), 0),
				FromID: m.FromID,
				Out:    m.Out,
			})
		}
	}
	return false
}

// advanceHistoryCursor moves the GetHistory offset to the last message's ID.
// Returns false when the tail couldn't be cast to *tg.Message (shouldn't
// happen in practice — returns as a safety net).
func advanceHistoryCursor(req *tg.MessagesGetHistoryRequest, messages []tg.MessageClass) bool {
	lastMsg := messages[len(messages)-1]
	m, ok := lastMsg.(*tg.Message)
	if !ok {
		return false
	}
	req.OffsetID = m.ID
	req.AddOffset = 0
	return true
}

// buildUserMap indexes a slice of Telegram UserClass values by their
// numeric user ID so downstream message emission can look up sender
// display metadata without a second API round-trip per message.
func buildUserMap(users []tg.UserClass) map[int64]*tg.User {
	m := make(map[int64]*tg.User, len(users))
	for _, u := range users {
		if tu, ok := u.(*tg.User); ok {
			m[tu.ID] = tu
		}
	}
	return m
}

// attachMediaMetadata annotates a per-message doc with a compact attachment
// summary so the chat UI can render attachment chips without a separate
// /related round-trip per message.
func attachMediaMetadata(msgDoc *model.Document, mediaDoc model.Document) {
	if msgDoc.Metadata == nil {
		msgDoc.Metadata = map[string]any{}
	}
	att := map[string]any{
		"id":        mediaDoc.ID.String(),
		"source_id": mediaDoc.SourceID,
		"mime_type": mediaDoc.MimeType,
		"size":      mediaDoc.Size,
	}
	if filename, _ := mediaDoc.Metadata["filename"].(string); filename != "" {
		att["filename"] = filename
	} else {
		att["filename"] = mediaDoc.Title
	}
	existing, _ := msgDoc.Metadata["attachments"].([]map[string]any)
	msgDoc.Metadata["attachments"] = append(existing, att)
}

// resolveSenderID picks the numeric sender ID for a Telegram message
// across group chats and DMs. Group messages carry m.FromID explicitly.
// DMs commonly leave FromID nil because the sender is implicit: if
// m.Out=true the caller sent it (selfID), otherwise the DM peer sent
// it (dmPeerID). Returns 0 when nothing attributable is available
// (channel posts, service messages, or group DMs where the sender
// wasn't in the dialog batch).
func resolveSenderID(m *tg.Message, selfID, dmPeerID int64) int64 {
	if u, ok := m.FromID.(*tg.PeerUser); ok && u.UserID != 0 {
		return u.UserID
	}
	if dmPeerID == 0 {
		return 0
	}
	if m.Out {
		return selfID
	}
	return dmPeerID
}

func (c *Connector) makeMessageDoc(m *tg.Message, chatName, chatID, windowSourceID string, userMap map[int64]*tg.User, selfID, dmPeerID int64) model.Document {
	sourceID := fmt.Sprintf(msgSourceIDFormat, chatID, m.ID)

	relations := c.messageRelations(m, chatID, windowSourceID)
	metadata := c.messageMetadata(m, chatName, chatID, userMap, selfID, dmPeerID)

	return model.Document{
		ID:             model.DocumentID("telegram", c.name, sourceID),
		SourceType:     "telegram",
		SourceName:     c.name,
		SourceID:       sourceID,
		Title:          chatName,
		Content:        m.Message,
		Metadata:       metadata,
		Relations:      relations,
		ConversationID: chatID,
		Hidden:         true,
		Visibility:     "private",
		CreatedAt:      time.Unix(int64(m.Date), 0),
	}
}

// messageRelations builds the outgoing edges for a per-message document: its
// enclosing window (when present) and a reply-to edge (when the message
// replies to another, optionally in a different chat).
func (c *Connector) messageRelations(m *tg.Message, chatID, windowSourceID string) []model.Relation {
	relations := make([]model.Relation, 0, 2)
	if windowSourceID != "" {
		relations = append(relations, model.Relation{
			Type:           model.RelationMemberOfWindow,
			TargetSourceID: windowSourceID,
			TargetID:       model.DocumentID("telegram", c.name, windowSourceID).String(),
		})
	}
	h, ok := m.ReplyTo.(*tg.MessageReplyHeader)
	if !ok || h.ReplyToMsgID <= 0 {
		return relations
	}
	targetChatID := chatID
	if h.ReplyToPeerID != nil {
		resolved, ok := peerChatID(h.ReplyToPeerID)
		if !ok {
			resolved = ""
		}
		targetChatID = resolved
	}
	if targetChatID == "" {
		return relations
	}
	replyTargetSourceID := fmt.Sprintf(msgSourceIDFormat, targetChatID, h.ReplyToMsgID)
	relations = append(relations, model.Relation{
		Type:           model.RelationReplyTo,
		TargetSourceID: replyTargetSourceID,
		TargetID:       model.DocumentID("telegram", c.name, replyTargetSourceID).String(),
	})
	return relations
}

// messageMetadata assembles the Metadata map for a per-message document with
// chat/message identifiers plus optional sender info looked up in userMap.
func (c *Connector) messageMetadata(m *tg.Message, chatName, chatID string, userMap map[int64]*tg.User, selfID, dmPeerID int64) map[string]any {
	metadata := map[string]any{
		"chat_id":    chatID,
		"chat_name":  chatName,
		"message_id": m.ID,
	}
	senderID := resolveSenderID(m, selfID, dmPeerID)
	if senderID == 0 {
		return metadata
	}
	metadata["sender_id"] = senderID
	user, known := userMap[senderID]
	if !known {
		return metadata
	}
	metadata["sender_name"] = userDisplayName(user)
	if user.Username != "" {
		metadata["sender_username"] = user.Username
	}
	if hasDownloadableAvatar(user) {
		metadata["sender_avatar_key"] = AvatarSourceID(senderID)
	}
	return metadata
}

// windowMessages groups consecutive messages from a single chat into
// "conversation windows" and emits one Document per window. A window is closed
// (and a new one started) when the gap between two messages exceeds
// conversationWindowGap, OR when adding the next message would push the window
// past conversationWindowMaxChars.
//
// Input records may be in any order — they are sorted by date ascending here
// before windowing so the resulting windows are chronological regardless of
// how the records arrived from the API.
func (c *Connector) windowMessages(records []messageRecord, chatName, chatID string, userMap map[int64]*tg.User, selfID, dmPeerID int64) ([]model.Document, map[int]string) {
	msgIDToWindow := map[int]string{}
	if len(records) == 0 {
		return nil, msgIDToWindow
	}

	// Sort chronologically (oldest first) so windows reflect actual conversation flow.
	sort.Slice(records, func(i, j int) bool {
		return records[i].Date.Before(records[j].Date)
	})

	var docs []model.Document
	var window []messageRecord
	var windowChars int

	flush := func() {
		if len(window) == 0 {
			return
		}
		doc := c.makeWindowDoc(window, chatName, chatID, userMap, selfID, dmPeerID)
		docs = append(docs, doc)
		for _, r := range window {
			msgIDToWindow[r.ID] = doc.SourceID
		}
		window = nil
		windowChars = 0
	}

	for _, rec := range records {
		newSize := windowChars + len(rec.Text)
		if len(window) > 0 {
			gap := rec.Date.Sub(window[len(window)-1].Date)
			if gap > conversationWindowGap || newSize > conversationWindowMaxChars {
				flush()
				newSize = len(rec.Text)
			}
		}
		window = append(window, rec)
		windowChars = newSize
	}
	flush()

	return docs, msgIDToWindow
}

// messageLine is the per-entry shape inside a window doc's
// message_lines metadata array. Carries exactly the identity bits the
// search card needs to render a message row without a secondary fetch,
// plus the id/created_at the chat view needs for anchor navigation.
// Kept as a plain map[string]any when emitted to avoid any encoding
// surprises across the index → response boundary.
func buildMessageLine(r messageRecord, userMap map[int64]*tg.User, selfID, dmPeerID int64) map[string]any {
	line := map[string]any{
		"id":         r.ID,
		"text":       r.Text,
		"created_at": r.Date.Format(time.RFC3339),
	}
	probe := &tg.Message{FromID: r.FromID, Out: r.Out}
	if senderID := resolveSenderID(probe, selfID, dmPeerID); senderID != 0 {
		line["sender_id"] = senderID
		if user, known := userMap[senderID]; known {
			line["sender_name"] = userDisplayName(user)
			if user.Username != "" {
				line["sender_username"] = user.Username
			}
			if hasDownloadableAvatar(user) {
				line["sender_avatar_key"] = AvatarSourceID(senderID)
			}
		}
	}
	return line
}

// makeWindowDoc converts a non-empty slice of message records into a single
// Document. The window's content is the joined message texts (preserving
// message boundaries with newlines). CreatedAt is the latest message in the
// window, so recency decay reflects when the conversation last had activity.
//
// The per-line message_lines metadata array is what drives the search
// card's match-mode rendering (via highlight→line mapping) and the
// semantic-fallback bookended preview. One array, two consumers.
func (c *Connector) makeWindowDoc(window []messageRecord, chatName, chatID string, userMap map[int64]*tg.User, selfID, dmPeerID int64) model.Document {
	first := window[0]
	last := window[len(window)-1]

	texts := make([]string, len(window))
	messageIDs := make([]int, len(window))
	messageLines := make([]map[string]any, len(window))
	for i, r := range window {
		texts[i] = r.Text
		messageIDs[i] = r.ID
		messageLines[i] = buildMessageLine(r, userMap, selfID, dmPeerID)
	}
	content := strings.Join(texts, "\n")

	// Key the window by its FIRST message only, not firstID-lastID. Telegram
	// opts out of deletion sync, so if identity encoded the tail boundary, a
	// window that extends on a later run (15-20 → 15-22) would get a new
	// SourceID and orphan the old doc in the index forever. Keying by firstID
	// makes the extended window overwrite the prior one via the same
	// DocumentID. Windowing decisions for [0..i] depend only on [0..i], so
	// every window but the last is byte-identical across runs; only the last
	// either extends (same firstID → overwrite) or flushes at the same
	// boundary — neither orphans.
	sourceID := fmt.Sprintf("%s:%d", chatID, first.ID)

	return model.Document{
		ID:         model.DocumentID("telegram", c.name, sourceID),
		SourceType: "telegram",
		SourceName: c.name,
		SourceID:   sourceID,
		Title:      chatName,
		Content:    content,
		Metadata: map[string]any{
			"chat_name":            chatName,
			"chat_id":              chatID,
			"first_message_id":     first.ID,
			"last_message_id":      last.ID,
			"message_count":        len(window),
			"date_range_start":     first.Date.Format(time.RFC3339),
			"date_range_end":       last.Date.Format(time.RFC3339),
			"anchor_message_id":    first.ID,
			"anchor_created_at":    first.Date.Format(time.RFC3339),
			"included_message_ids": messageIDs,
			"message_lines":        messageLines,
		},
		ConversationID: chatID,
		Visibility:     "private",
		CreatedAt:      last.Date,
	}
}

func (c *Connector) matchesChatFilter(name, id string) bool {
	if len(c.chatFilter) == 0 {
		return true
	}
	nameLower := strings.ToLower(name)
	for _, f := range c.chatFilter {
		if strings.ToLower(f) == nameLower || f == id {
			return true
		}
	}
	return false
}

func chatTitle(chat tg.ChatClass) string {
	switch c := chat.(type) {
	case *tg.Chat:
		return c.Title
	case *tg.Channel:
		return c.Title
	default:
		return "Unknown"
	}
}

// peerChatID extracts the bare numeric identifier from a Telegram peer,
// matching the format produced by chatIdentifier and the DM branch in
// fetchChatsAndDMs. Returns false for unknown peer types (e.g. secret
// chats) so callers can skip emitting relations they can't target.
func peerChatID(p tg.PeerClass) (string, bool) {
	switch v := p.(type) {
	case *tg.PeerUser:
		return strconv.FormatInt(v.UserID, 10), true
	case *tg.PeerChat:
		return strconv.FormatInt(v.ChatID, 10), true
	case *tg.PeerChannel:
		return strconv.FormatInt(v.ChannelID, 10), true
	default:
		return "", false
	}
}

func chatIdentifier(chat tg.ChatClass) string {
	switch c := chat.(type) {
	case *tg.Chat:
		return strconv.FormatInt(c.ID, 10)
	case *tg.Channel:
		return strconv.FormatInt(c.ID, 10)
	default:
		return "0"
	}
}

func chatToInputPeer(chat tg.ChatClass) tg.InputPeerClass {
	switch c := chat.(type) {
	case *tg.Chat:
		return &tg.InputPeerChat{ChatID: c.ID}
	case *tg.Channel:
		return &tg.InputPeerChannel{ChannelID: c.ID, AccessHash: c.AccessHash}
	default:
		return nil
	}
}

func userDisplayName(u *tg.User) string {
	return DisplayName(u)
}

// DisplayName returns a human-readable label for a Telegram user,
// preferring the concatenated first + last name, falling back through
// username to a "User <id>" placeholder. Exposed so the auth handler
// can use the same rule when persisting self-identity.
func DisplayName(u *tg.User) string {
	if u == nil {
		return ""
	}
	if u.FirstName != "" && u.LastName != "" {
		return u.FirstName + " " + u.LastName
	}
	if u.FirstName != "" {
		return u.FirstName
	}
	if u.Username != "" {
		return u.Username
	}
	return "User " + strconv.FormatInt(u.ID, 10)
}

// mediaToDocument turns a single Telegram message carrying downloadable
// media into a sibling Document. The text caption (m.Message) is preserved
// as the doc's Content so it's searchable independently of the windowed
// text document that already holds the same caption.
//
// Returns ok=false (and emits no doc) when:
//   - the media kind isn't downloadable (webpage/geo/poll/etc.)
//   - the download itself fails (expired file reference, network, etc.)
//
// Media whose advertised size exceeds maxMediaDownloadBytes is NOT downloaded:
// we emit a metadata-only stub (filename/size/caption, no cached bytes, no
// extraction) so the message keeps a searchable attachment reference without
// risking an OOM from buffering a multi-GB file.
//
// Eager cache population runs inline — the bytes are already in memory
// from the download, so skipping the Put would mean the first preview
// request has no way to recover (Telegram file references expire).
// fetchMediaContent downloads a message's media (unless its advertised size
// exceeds maxMediaDownloadBytes, in which case it's skipped to avoid buffering
// a multi-GB file in memory), eagerly caches the bytes, and extracts any text.
// Returns the resolved size and extracted content. ok=false means the download
// itself failed and the caller should drop the media doc; an oversized skip
// still returns ok=true with the advertised size so a metadata-only stub is
// emitted.
func (c *Connector) fetchMediaContent(ctx context.Context, dl mediaDownloader, loc tg.InputFileLocationClass, mimeType, sourceID string, advertisedSize int64) (size int64, extracted string, ok bool) {
	if advertisedSize > maxMediaDownloadBytes {
		return advertisedSize, "", true
	}
	data, err := dl.Download(ctx, loc)
	if err != nil {
		return 0, "", false
	}
	if c.binaryStore != nil && c.cacheConfig.Mode == "eager" {
		_ = c.binaryStore.Put(ctx, "telegram", c.name, sourceID, bytes.NewReader(data), int64(len(data)))
	}
	if c.extractor != nil && c.extractor.CanExtract(mimeType) {
		if out, err := c.extractor.Extract(ctx, mimeType, data); err == nil {
			extracted = out
		}
	}
	return int64(len(data)), extracted, true
}

func (c *Connector) mediaToDocument(ctx context.Context, dl mediaDownloader, m *tg.Message, chatName, chatID string) (model.Document, bool) {
	loc, mimeType, filename, advertisedSize, ok := mediaLocation(m.Media)
	if !ok {
		return model.Document{}, false
	}

	// Photos have no filename attribute; synthesize one so the download
	// endpoint can serve a sensible Content-Disposition without
	// falling back to the chat name as a filename.
	if filename == "" && mimeType == "image/jpeg" {
		filename = fmt.Sprintf("photo-%d.jpg", m.ID)
	}

	sourceID := fmt.Sprintf("%s:%d:media", chatID, m.ID)

	size, extracted, ok := c.fetchMediaContent(ctx, dl, loc, mimeType, sourceID, advertisedSize)
	if !ok {
		// Download failed — best-effort, the message text still produces a
		// window doc.
		return model.Document{}, false
	}

	content := extracted
	if content == "" {
		content = m.Message
	}

	title := filename
	if title == "" {
		title = chatName
	}

	metadata := map[string]any{
		"chat_name":    chatName,
		"chat_id":      chatID,
		"content_type": mimeType,
	}
	if filename != "" {
		metadata["filename"] = filename
	}
	if m.Message != "" {
		metadata["caption"] = m.Message
	}

	parentMsgSourceID := fmt.Sprintf(msgSourceIDFormat, chatID, m.ID)

	return model.Document{
		ID:         model.DocumentID("telegram", c.name, sourceID),
		SourceType: "telegram",
		SourceName: c.name,
		SourceID:   sourceID,
		Title:      title,
		Content:    content,
		MimeType:   mimeType,
		Size:       size,
		Metadata:   metadata,
		Relations: []model.Relation{{
			Type:           model.RelationAttachmentOf,
			TargetSourceID: parentMsgSourceID,
			TargetID:       model.DocumentID("telegram", c.name, parentMsgSourceID).String(),
		}},
		ConversationID: chatID,
		Visibility:     "private",
		CreatedAt:      time.Unix(int64(m.Date), 0),
	}, true
}

// mediaLocation inspects a message's media and returns the
// InputFileLocation needed to download it, plus the sidecar metadata
// (mime type, filename, size) the indexer needs.
//
// Returns ok=false for non-downloadable media: webpages, geo points,
// polls, contacts, games, invoices, venues, unsupported types, and the
// empty placeholder. Photos always report size=0 here because the
// advertised size lives on the individual PhotoSize entry, not the
// parent media object — callers compensate from the downloaded bytes.
func mediaLocation(media tg.MessageMediaClass) (loc tg.InputFileLocationClass, mimeType, filename string, size int64, ok bool) {
	switch m := media.(type) {
	case *tg.MessageMediaPhoto:
		photo, pok := m.Photo.AsNotEmpty()
		if !pok {
			return nil, "", "", 0, false
		}
		thumbType, photoSize, sok := largestPhotoSize(photo.Sizes)
		if !sok {
			return nil, "", "", 0, false
		}
		return &tg.InputPhotoFileLocation{
			ID:            photo.ID,
			AccessHash:    photo.AccessHash,
			FileReference: photo.FileReference,
			ThumbSize:     thumbType,
		}, "image/jpeg", "", photoSize, true

	case *tg.MessageMediaDocument:
		doc, dok := m.Document.AsNotEmpty()
		if !dok {
			return nil, "", "", 0, false
		}
		if isSticker(doc) {
			return nil, "", "", 0, false
		}
		return &tg.InputDocumentFileLocation{
			ID:            doc.ID,
			AccessHash:    doc.AccessHash,
			FileReference: doc.FileReference,
			ThumbSize:     "",
		}, doc.MimeType, documentFilename(doc), doc.Size, true
	}
	return nil, "", "", 0, false
}

// isSticker reports whether a Telegram document is a sticker (animated
// .tgs, static .webp, or video .webm sticker). Sticker documents always
// carry a *tg.DocumentAttributeSticker in their Attributes slice.
func isSticker(doc *tg.Document) bool {
	for _, attr := range doc.Attributes {
		if _, ok := attr.(*tg.DocumentAttributeSticker); ok {
			return true
		}
	}
	return false
}

// largestPhotoSize picks the largest downloadable PhotoSize from a
// Telegram photo's sizes array and returns its type (used as ThumbSize
// in InputPhotoFileLocation) and advertised byte size.
func largestPhotoSize(sizes []tg.PhotoSizeClass) (string, int64, bool) {
	var bestType string
	var bestSize int64
	found := false
	for _, s := range sizes {
		typ, size, ok := downloadablePhotoSize(s)
		if !ok {
			continue
		}
		if size > bestSize {
			bestType = typ
			bestSize = size
			found = true
		}
	}
	return bestType, bestSize, found
}

// downloadablePhotoSize returns the (type, byte size) of a single PhotoSize
// variant when it's downloadable from the file servers. Stripped/Cached/Path
// previews return ok=false and are skipped by largestPhotoSize. Progressive
// sizes report their largest Sizes[] entry.
func downloadablePhotoSize(s tg.PhotoSizeClass) (string, int64, bool) {
	switch ps := s.(type) {
	case *tg.PhotoSize:
		return ps.Type, int64(ps.Size), true
	case *tg.PhotoSizeProgressive:
		var last int
		for _, sz := range ps.Sizes {
			if sz > last {
				last = sz
			}
		}
		return ps.Type, int64(last), true
	}
	return "", 0, false
}

// documentFilename extracts the filename attribute from a Telegram
// document. Returns "" when no filename attribute is present (voice
// notes, round videos, stickers — all rely on auto-generated names).
func documentFilename(doc *tg.Document) string {
	for _, attr := range doc.Attributes {
		if fn, ok := attr.(*tg.DocumentAttributeFilename); ok {
			return fn.FileName
		}
	}
	return ""
}

func extractMessages(result tg.MessagesMessagesClass) []tg.MessageClass {
	switch r := result.(type) {
	case *tg.MessagesMessages:
		return r.Messages
	case *tg.MessagesMessagesSlice:
		return r.Messages
	case *tg.MessagesChannelMessages:
		return r.Messages
	default:
		return nil
	}
}

// extractHistoryUsers returns the Users slice from a GetHistory response.
// Telegram populates this with senders of forwarded messages, reply
// targets, and participants referenced by the returned messages — useful
// for resolving sender display info without a second API call.
func extractHistoryUsers(result tg.MessagesMessagesClass) []tg.UserClass {
	switch r := result.(type) {
	case *tg.MessagesMessages:
		return r.Users
	case *tg.MessagesMessagesSlice:
		return r.Users
	case *tg.MessagesChannelMessages:
		return r.Users
	default:
		return nil
	}
}

// hasDownloadableAvatar reports whether a Telegram user has a profile
// photo the connector can fetch. Returns false for accounts that never
// set a photo or whose photo is the empty placeholder.
func hasDownloadableAvatar(u *tg.User) bool {
	if u == nil {
		return false
	}
	photo, ok := u.Photo.(*tg.UserProfilePhoto)
	return ok && photo.PhotoID != 0
}

// ensureAvatarCached fetches and caches a Telegram user's profile photo
// if one exists and isn't already in the binary store. No-op when the
// user has no photo, when the store is unwired, or when the connector
// isn't in eager cache mode. Failures are silent — avatar pipeline
// failures must never block message indexing, and the frontend has an
// initials fallback.
func (c *Connector) ensureAvatarCached(ctx context.Context, dl mediaDownloader, user *tg.User) {
	if c.binaryStore == nil || c.cacheConfig.Mode != "eager" {
		return
	}
	if !hasDownloadableAvatar(user) {
		return
	}

	sourceID := AvatarSourceID(user.ID)
	if exists, _ := c.binaryStore.Exists(ctx, "telegram", c.name, sourceID); exists {
		return
	}

	photo, ok := user.Photo.(*tg.UserProfilePhoto)
	if !ok {
		return
	}

	loc := &tg.InputPeerPhotoFileLocation{
		Big:     false,
		Peer:    &tg.InputPeerUser{UserID: user.ID, AccessHash: user.AccessHash},
		PhotoID: photo.PhotoID,
	}
	data, err := dl.Download(ctx, loc)
	if err != nil || len(data) == 0 {
		return
	}

	_ = c.binaryStore.Put(ctx, "telegram", c.name, sourceID, bytes.NewReader(data), int64(len(data)))
}
