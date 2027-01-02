// Package memberapi:
//
//	members := memberapi.New(memberapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Store: store, Key: key, Admin: perms.Require("members", "manage")})
//	err := members.Init()
//	n, err := members.Numbers(ctx, id) // n.Views, n.Likes, n.Verified
//
// Routes: GET PUT DELETE /api/members/likes/:id  GET POST /api/members/check  /api/members/admin
// Custom: Config{Exists: isShop, OnDecide: tellUser, Kinds: []string{"id_card", "passport"}}
package memberapi

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbtable "github.com/SORNISITH/db-table"
	"github.com/gin-gonic/gin"
)

// Status of a check.
const (
	Waiting = "waiting"
	Passed  = "passed"
	Refused = "refused"
)

const (
	maxFiles = 3
	maxSize  = 8 << 20 // bytes of one file
)

// Store [Interface]: keeps the encrypted documents; fileapi.Disk{Dir: "./uploads"} and fileapi.S3 fit.
type Store interface {
	Save(ctx context.Context, id string, content io.Reader) error
	Open(ctx context.Context, id string) (io.ReadCloser, error)
	Delete(ctx context.Context, id string) error
}

// Check [Public]: the request of a user to be verified; the documents are deleted after the decision, or kept with Config.Keep.
type Check struct {
	UserID    string `json:"user_id" db:"user_id,key,size=191"`
	Kind      string `json:"kind" db:"kind,size=40"`              // one of Config.Kinds
	Name      string `json:"name" db:"name,size=100"`             // as in the document
	Status    string `json:"status" db:"status,size=10,index"`    // Waiting, Passed or Refused
	Reason    string `json:"reason" db:"reason,size=500"`         // why it is refused, the user reads it
	Files     string `json:"-" db:"files,size=200"`               // IDs in the Store, with ","
	Count     int    `json:"files" db:"-"`                        // number of documents
	CreatedAt int64  `json:"created_at" db:"created_at,index"`    // milliseconds
	DecidedAt int64  `json:"decided_at" db:"decided_at"`          // 0 = not yet
	DecidedBy string `json:"decided_by" db:"decided_by,size=191"` // user ID of the admin
	Shop      string `json:"shop" db:"-"`                         // from Config.Fill: name of the shop of this user
	ShopState string `json:"shop_state" db:"-"`                   // from Config.Fill: "open", "blocked" ...
}

// Numbers [Public]: what everybody sees about a member.
type Numbers struct {
	Views    int64 `json:"views"`
	Likes    int64 `json:"likes"`
	Verified bool  `json:"verified"`
}

// views [Private]: how often the page of a member was opened.
type views struct {
	ID    string `db:"id,key,size=191"`
	Count int64  `db:"views"`
}

// visit [Private]: one visitor of a page on one day, deleted on the next day.
type visit struct {
	ID  string `db:"id,key,size=64"` // hash of member, visitor and day
	Day string `db:"day,size=10,index"`
}

// like [Private]: one like of a user.
type like struct {
	ID        string `db:"id,key,size=64"` // hash of both users
	MemberID  string `db:"member_id,size=191,index"`
	UserID    string `db:"user_id,size=191,index"`
	CreatedAt int64  `db:"created_at"`
}

// Config [Public]: settings and dependencies.
type Config struct {
	Router      gin.IRouter                                              // r, or nil -> no routes
	Auth        authapi.Authenticator                                    // required with Router
	DB          *sql.DB                                                  // required
	Dialect     string                                                   // "sqlite" (default) | "postgres" | "mysql"
	TablePrefix string                                                   // "nz_member_" (default)
	Prefix      string                                                   // "/api/members" (default)
	Store       Store                                                    // fileapi.Disk{Dir: "./uploads"}; nil -> no check of documents
	Key         []byte                                                   // 32 bytes or more, encrypts the documents; required with Store
	OldKeys     [][]byte                                                 // [][]byte{oldKey}: still opens documents, never used for new ones
	Keep        bool                                                     // true -> accepted documents stay, encrypted, until the user is deleted; false (default): deleted after the decision
	Kinds       []string                                                 // []string{"id_card", "passport", "business"} (default)
	Least       map[string]int                                           // {"id_card": 3, "passport": 2}, pictures of one kind; 1 (default), 3 at most
	Exists      func(ctx context.Context, id string) (bool, error)       // who can get likes; nil -> everybody
	OnAsk       func(ctx context.Context, check Check)                   // tell the staff that documents wait
	OnDecide    func(ctx context.Context, check Check)                   // tell the user
	Find        func(ctx context.Context, text string) ([]string, error) // user IDs for the search of the Admin: shops with this name or phone
	Fill        func(ctx context.Context, checks []Check) error          // sets Shop and ShopState in the list of the Admin
	Admin       gin.HandlerFunc                                          // perms.Require("members", "manage"); nil -> no admin routes
	Logger      *slog.Logger                                             // slog.Default() (default)
}

// Error [Public]: a message for the user with its HTTP status.
type Error struct {
	Status  int
	Message string
}

// Error [Public]: returns the message.
func (e *Error) Error() string { return e.Message }

// ErrNotFound [Public]: there is no such member or check.
var ErrNotFound error = &Error{http.StatusNotFound, "not found"}

// refuse [Private]: makes an error that the user can read.
func refuse(message string) error { return &Error{http.StatusBadRequest, message} }

// Module [Public]: likes, views and ID checks of members.
type Module struct {
	config Config
	views  dbtable.Table[views]
	likes  dbtable.Table[like]
	checks dbtable.Table[Check]
	boxes  []cipher.AEAD // the first one is for Key, then OldKeys

	visits dbtable.Table[visit]
	day    atomic.Value // the day when old visits were deleted
}

// New [Public]: creates the module.
func New(config Config) *Module {
	for value, fallback := range map[*string]string{&config.Dialect: "sqlite", &config.TablePrefix: "nz_member_", &config.Prefix: "/api/members"} {
		if *value == "" {
			*value = fallback
		}
	}
	if len(config.Kinds) == 0 {
		config.Kinds = []string{"id_card", "passport", "business"}
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	return &Module{config: config, views: dbtable.Table[views]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "views"},
		visits: dbtable.Table[visit]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "visits"},
		likes:  dbtable.Table[like]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "likes"},
		checks: dbtable.Table[Check]{DB: config.DB, Dialect: config.Dialect, Name: config.TablePrefix + "checks"}}
}

// Init [Public]: creates the tables and mounts the routes.
func (m *Module) Init() error {
	c := m.config
	if c.DB == nil || c.Router != nil && c.Auth == nil {
		return errors.New("member-api: DB is required, and Auth with Router")
	}
	if c.Store != nil {
		if len(c.Key) < 32 {
			return errors.New("member-api: Key needs 32 bytes or more")
		}
		for _, key := range append([][]byte{c.Key}, c.OldKeys...) {
			sum := sha256.Sum256(append([]byte("member-api:"), key...))
			block, err := aes.NewCipher(sum[:])
			if err != nil {
				return err
			}
			box, err := cipher.NewGCM(block)
			if err != nil {
				return err
			}
			m.boxes = append(m.boxes, box)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := errors.Join(m.views.Sync(ctx), m.visits.Sync(ctx), m.likes.Sync(ctx), m.checks.Sync(ctx)); err != nil {
		return fmt.Errorf("member-api: %w", err)
	}
	if c.Router != nil {
		m.mount()
	}
	return nil
}

// Numbers [Public]: returns the views, likes and the check of a member.
func (m *Module) Numbers(ctx context.Context, id string) (n Numbers, err error) {
	seen, err := m.views.Find(ctx, "WHERE id = ?", id)
	if err != nil {
		return n, err
	}
	if len(seen) > 0 {
		n.Views = seen[0].Count
	}
	if n.Likes, err = m.count(ctx, id); err != nil {
		return n, err
	}
	check, err := m.Check(ctx, id)
	if errors.Is(err, ErrNotFound) {
		err = nil
	}
	n.Verified = check.Status == Passed
	return n, err
}

// count [Private]: returns the number of likes.
func (m *Module) count(ctx context.Context, id string) (n int64, err error) {
	query := "SELECT COUNT(*) FROM " + m.likes.Name + " WHERE member_id = ?"
	if m.config.Dialect == "postgres" {
		query = strings.Replace(query, "?", "$1", 1)
	}
	return n, m.config.DB.QueryRowContext(ctx, query, id).Scan(&n)
}

// View [Public]: counts a visit of the page of a member, once a day for each visitor: members.View(ctx, id, c.ClientIP()+c.Request.UserAgent()).
func (m *Module) View(ctx context.Context, id, visitor string) error {
	today := time.Now().UTC().Format(time.DateOnly)
	if m.day.Swap(today) != today {
		if _, err := m.visits.Exec(ctx, "DELETE FROM {t} WHERE day < ?", today); err != nil {
			m.config.Logger.Error("member-api: delete old visits", "error", err)
		}
	}
	// With Key nobody can guess the address of a visitor from the table.
	mac := hmac.New(sha256.New, m.config.Key)
	_, _ = mac.Write([]byte(id + "\x00" + visitor + "\x00" + today))
	key := hex.EncodeToString(mac.Sum(nil))
	if old, err := m.visits.Find(ctx, "WHERE id = ?", key); err != nil || len(old) > 0 {
		return err
	}
	if err := m.visits.Insert(ctx, visit{key, today}); err != nil {
		if old, again := m.visits.Find(ctx, "WHERE id = ?", key); again == nil && len(old) > 0 {
			return nil // the same visitor in the same moment
		}
		return err
	}
	add := func() (int64, error) { return m.views.Exec(ctx, "UPDATE {t} SET views = views + 1 WHERE id = ?", id) }
	n, err := add()
	if err != nil || n > 0 {
		return err
	}
	if err := m.views.Insert(ctx, views{id, 1}); err != nil { // another request was first
		if n, again := add(); again == nil && n > 0 {
			return nil
		}
		return err
	}
	return nil
}

// likeID [Private]: the same for the same two users.
func likeID(userID, id string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(userID+"\x00"+id)))
}

// Liked [Public]: reports whether a user likes a member.
func (m *Module) Liked(ctx context.Context, userID, id string) (bool, error) {
	found, err := m.likes.Find(ctx, "WHERE id = ?", likeID(userID, id))
	return len(found) > 0, err
}

// Like [Public]: saves or removes the like of a user.
func (m *Module) Like(ctx context.Context, userID, id string, on bool) error {
	key := likeID(userID, id)
	if !on {
		_, err := m.likes.Exec(ctx, "DELETE FROM {t} WHERE id = ?", key)
		return err
	}
	if userID == id {
		return refuse("you cannot like yourself")
	}
	if m.config.Exists != nil {
		if ok, err := m.config.Exists(ctx, id); err != nil {
			return err
		} else if !ok {
			return ErrNotFound
		}
	}
	if old, err := m.Liked(ctx, userID, id); err != nil || old {
		return err
	}
	if err := m.likes.Insert(ctx, like{key, id, userID, time.Now().UnixMilli()}); err != nil {
		if old, again := m.Liked(ctx, userID, id); again == nil && old { // two clicks at the same moment
			return nil
		}
		return err
	}
	return nil
}

// Check [Public]: returns the check of a user, or ErrNotFound.
func (m *Module) Check(ctx context.Context, userID string) (Check, error) {
	found, err := m.checks.Find(ctx, "WHERE user_id = ?", userID)
	if err != nil {
		return Check{}, err
	}
	if len(found) == 0 {
		return Check{}, ErrNotFound
	}
	found[0].Count = len(ids(found[0]))
	return found[0], nil
}

// Sent [Public]: tells if a user sent documents that nobody refused.
func (m *Module) Sent(ctx context.Context, userID string) (bool, error) {
	check, err := m.Check(ctx, userID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil && (check.Status == Waiting || check.Status == Passed), err
}

// ids [Private]: the IDs of the documents.
func ids(c Check) []string {
	return strings.FieldsFunc(c.Files, func(r rune) bool { return r == ',' })
}

// Ask [Public]: saves the documents of a user and waits for the decision; a new request replaces the old one.
func (m *Module) Ask(ctx context.Context, userID, kind, name string, files [][]byte) (Check, error) {
	if m.boxes == nil {
		return Check{}, refuse("there is no check of documents")
	}
	name = strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(name, ""), "\x00", ""))
	switch {
	case !slices.Contains(m.config.Kinds, kind):
		return Check{}, refuse("choose the kind of the document")
	case name == "" || len([]rune(name)) > 100:
		return Check{}, refuse("write your name as in the document")
	case len(files) < max(m.config.Least[kind], 1) || len(files) > maxFiles:
		return Check{}, refuse(fmt.Sprintf("send %d to %d pictures", max(m.config.Least[kind], 1), maxFiles))
	}
	for _, file := range files {
		if len(file) > maxSize {
			return Check{}, refuse("a picture is too big, 8 MB at most")
		}
		if typeOf(file) == "" {
			return Check{}, refuse("send JPEG, PNG, WebP or PDF")
		}
	}
	old, err := m.Check(ctx, userID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return old, err
	}
	if old.Status == Passed {
		return old, refuse("you are verified already")
	}
	check := Check{UserID: userID, Kind: kind, Name: name, Status: Waiting, Count: len(files), CreatedAt: time.Now().UnixMilli()}
	var saved []string
	for _, file := range files {
		id := rand.Text()
		saved = append(saved, id)
		nonce := make([]byte, m.boxes[0].NonceSize())
		_, _ = rand.Read(nonce) // never fails
		if err := m.config.Store.Save(ctx, id, bytes.NewReader(m.boxes[0].Seal(nonce, nonce, file, []byte(id)))); err != nil {
			m.forget(ctx, saved)
			return check, err
		}
	}
	check.Files = strings.Join(saved, ",")
	err = dbtable.Tx(ctx, m.config.DB, func(tx *sql.Tx) error {
		table := m.checks.In(tx)
		if _, err := table.Exec(ctx, "DELETE FROM {t} WHERE user_id = ? AND status <> ?", userID, Passed); err != nil {
			return err
		}
		return table.Insert(ctx, check)
	})
	if err != nil {
		m.forget(ctx, saved)
		return check, err
	}
	m.forget(ctx, ids(old))
	if m.config.OnAsk != nil {
		m.config.OnAsk(context.WithoutCancel(ctx), check)
	}
	return check, nil
}

// forget [Private]: deletes documents.
func (m *Module) forget(ctx context.Context, files []string) {
	ctx = context.WithoutCancel(ctx)
	for _, id := range files {
		if m.config.Store == nil {
			return
		}
		if err := m.config.Store.Delete(ctx, id); err != nil {
			m.config.Logger.Error("member-api: a document is not deleted", "id", id, "error", err)
		}
	}
}

// typeOf [Private]: the type of a document by its content, "" = not allowed.
func typeOf(file []byte) string {
	kind := http.DetectContentType(file)
	if slices.Contains([]string{"image/jpeg", "image/png", "image/webp", "application/pdf"}, kind) {
		return kind
	}
	return ""
}

// Document [Public]: returns a document of a waiting check, with Config.Keep of an accepted one too; n starts at 0.
func (m *Module) Document(ctx context.Context, userID string, n int) ([]byte, error) {
	check, err := m.Check(ctx, userID)
	if err != nil {
		return nil, err
	}
	files := ids(check)
	if n < 0 || n >= len(files) || m.boxes == nil {
		return nil, ErrNotFound
	}
	content, err := m.config.Store.Open(ctx, files[n])
	if err != nil {
		return nil, err
	}
	defer content.Close()
	secret, err := io.ReadAll(content)
	if err != nil {
		return nil, err
	}
	if len(secret) < m.boxes[0].NonceSize() {
		return nil, errors.New("member-api: a document is broken")
	}
	size := m.boxes[0].NonceSize()
	for _, box := range m.boxes {
		var file []byte
		if file, err = box.Open(nil, secret[:size], secret[size:], []byte(files[n])); err == nil {
			return file, nil
		}
	}
	return nil, err
}

// Checks [Public]: returns 50 checks with this status, "" = all; waiting ones oldest first, the others newest first.
func (m *Module) Checks(ctx context.Context, status string, page int) ([]Check, error) {
	return m.Search(ctx, "", status, page)
}

// Search [Public]: Checks with this text in the name of the document, a user ID, or what Config.Find knows, "" = all.
func (m *Module) Search(ctx context.Context, text, status string, page int) ([]Check, error) {
	where, args := "WHERE (? = '' OR status = ?)", []any{status, status}
	if text = strings.TrimSpace(text); text != "" {
		like := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(text)) + "%"
		where, args = where+" AND (LOWER(name) LIKE ? ESCAPE '!' OR user_id = ?", append(args, like, text)
		if m.config.Find != nil {
			ids, err := m.config.Find(ctx, text)
			if err != nil {
				return nil, err
			}
			if ids = ids[:min(len(ids), 500)]; len(ids) > 0 {
				where += " OR user_id IN (?" + strings.Repeat(", ?", len(ids)-1) + ")"
				for _, id := range ids {
					args = append(args, id)
				}
			}
		}
		where += ")"
	}
	order := " ORDER BY created_at DESC, user_id"
	if status == Waiting {
		order = " ORDER BY created_at, user_id"
	}
	found, err := m.checks.Find(ctx, where+order+" LIMIT 50 OFFSET ?", append(args, (min(max(page, 1), 1_000_000)-1)*50)...)
	if err == nil && m.config.Fill != nil && len(found) > 0 {
		err = m.config.Fill(ctx, found)
	}
	for i := range found {
		found[i].Count = len(ids(found[i]))
	}
	return found, err
}

// Decide [Public]: accepts or refuses a user and deletes the documents, accepted ones stay with Config.Keep; false for a verified user takes the mark away.
func (m *Module) Decide(ctx context.Context, userID string, pass bool, reason, by string) (Check, error) {
	check, err := m.Check(ctx, userID)
	if err != nil {
		return check, err
	}
	if len([]rune(reason)) > 500 {
		return check, refuse("the reason is too long")
	}
	if pass && check.Status != Waiting {
		return check, refuse("there are no documents to accept")
	}
	files, seen, before := ids(check), check.Files, check.Status
	check.Status, check.Reason, check.DecidedAt, check.DecidedBy = Refused, reason, time.Now().UnixMilli(), by
	if pass {
		check.Status, check.Reason = Passed, ""
	}
	if pass && m.config.Keep {
		files = nil
	} else {
		check.Files, check.Count = "", 0
	}
	// The same documents that the admin saw, not newer ones.
	n, err := m.checks.Exec(ctx, "UPDATE {t} SET status = ?, reason = ?, files = ?, decided_at = ?, decided_by = ? WHERE user_id = ? AND files = ? AND status = ?", check.Status, check.Reason, check.Files, check.DecidedAt, by, userID, seen, before)
	if err != nil {
		return check, err
	}
	if n == 0 {
		return check, &Error{http.StatusConflict, "this has changed, look again"}
	}
	m.forget(ctx, files)
	if m.config.OnDecide != nil {
		m.config.OnDecide(context.WithoutCancel(ctx), check)
	}
	return check, nil
}

// DeleteUser [Public]: deletes the likes, views and documents of a user, for authapi.Config{OnDelete}.
func (m *Module) DeleteUser(ctx context.Context, userID string) error {
	check, err := m.Check(ctx, userID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	m.forget(ctx, ids(check))
	_, a := m.checks.Exec(ctx, "DELETE FROM {t} WHERE user_id = ?", userID)
	_, b := m.likes.Exec(ctx, "DELETE FROM {t} WHERE user_id = ? OR member_id = ?", userID, userID)
	_, c := m.views.Exec(ctx, "DELETE FROM {t} WHERE id = ?", userID)
	return errors.Join(a, b, c)
}
