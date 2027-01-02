package memberapi

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	authapi "github.com/SORNISITH/auth-api"
	dbconnector "github.com/SORNISITH/db-connector"
	"github.com/gin-gonic/gin"
)

type headerAuth struct{}

func (headerAuth) CurrentUser(c *gin.Context) (authapi.User, bool) {
	id := c.GetHeader("X-User")
	return authapi.User{ID: id}, id != ""
}
func (headerAuth) InjectUser() gin.HandlerFunc { return func(*gin.Context) {} }
func (a headerAuth) RequireAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := a.CurrentUser(c); !ok {
			c.AbortWithStatus(http.StatusUnauthorized)
		}
	}
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func eachDatabase(t *testing.T, test func(t *testing.T, config Config)) {
	for name, dsn := range map[string]string{
		"sqlite":   filepath.Join(t.TempDir(), "test.db"),
		"postgres": env("DB_TEST_POSTGRES_DSN", "postgres://nzshare:nzshare@127.0.0.1:5432/nzshare?sslmode=disable"),
		"mysql":    env("DB_TEST_MYSQL_DSN", "nzshare:nzshare@tcp(127.0.0.1:3306)/nzshare?parseTime=true"),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := dbconnector.Open(ctx, dbconnector.Config{Dialect: dbconnector.Dialect(name), DSN: dsn})
			if err != nil {
				if name == "sqlite" {
					t.Fatal(err)
				}
				t.Skip("no server: ", err)
			}
			prefix := fmt.Sprintf("member_test_%d_", time.Now().UnixNano()%1e10)
			t.Cleanup(func() {
				for _, table := range []string{"views", "visits", "likes", "checks"} {
					if _, err := db.DB.Exec("DROP TABLE IF EXISTS " + prefix + table); err != nil {
						t.Error(err)
					}
				}
				db.Close()
			})
			test(t, Config{DB: db.DB, Dialect: name, TablePrefix: prefix})
		})
	}
}

type memory struct {
	mu    sync.Mutex
	files map[string][]byte
}

func (s *memory) Save(_ context.Context, id string, content io.Reader) error {
	data, err := io.ReadAll(content)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[id] = data
	return err
}
func (s *memory) Open(_ context.Context, id string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.files[id])), nil
}
func (s *memory) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.files, id)
	return nil
}

func TestMembers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	eachDatabase(t, func(t *testing.T, config Config) {
		r, store, told, asked := gin.New(), &memory{files: map[string][]byte{}}, []string{}, 0
		config.Router, config.Auth, config.Store, config.Key = r, headerAuth{}, store, bytes.Repeat([]byte("k"), 32)
		config.Exists = func(_ context.Context, id string) (bool, error) { return id != "nobody", nil }
		config.OnAsk = func(_ context.Context, c Check) { asked++ }
		config.OnDecide = func(_ context.Context, c Check) { told = append(told, c.UserID+" "+c.Status+" "+c.Reason) }
		config.Admin = func(c *gin.Context) {
			if c.GetHeader("X-User") != "boss" {
				c.AbortWithStatus(http.StatusForbidden)
			}
		}
		m := New(config)
		if err := m.Init(); err != nil {
			t.Fatal(err)
		}
		do := func(user, method, path, kind, body string, status int) string {
			t.Helper()
			req := httptest.NewRequest(method, "/api/members"+path, strings.NewReader(body))
			req.Header.Set("X-User", user)
			req.Header.Set("Content-Type", kind)
			w := httptest.NewRecorder()
			if r.ServeHTTP(w, req); w.Code != status {
				t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, status, w.Body)
			}
			return w.Body.String()
		}
		const js = "application/json"
		ask := func(user, name string, status int, files ...string) string {
			t.Helper()
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			_ = form.WriteField("kind", "id_card")
			_ = form.WriteField("name", name)
			for _, file := range files {
				part, _ := form.CreateFormFile("file", "id.png")
				_, _ = part.Write([]byte(file))
			}
			form.Close()
			return do(user, "POST", "/check", form.FormDataContentType(), body.String(), status)
		}

		do("", "PUT", "/likes/ann", js, "", 401)
		do("ann", "PUT", "/likes/ann", js, "", 400)
		do("bob", "PUT", "/likes/nobody", js, "", 404)
		do("bob", "PUT", "/likes/ann", js, "", 200)
		if got := do("bob", "PUT", "/likes/ann", js, "", 200); got != `{"liked":true,"likes":1}` {
			t.Error(got)
		}
		do("eve", "PUT", "/likes/ann", js, "", 200)
		do("eve", "DELETE", "/likes/ann", js, "", 200)
		if got := do("", "GET", "/likes/ann", js, "", 200); got != `{"liked":false,"likes":1}` {
			t.Error(got)
		}
		for _, visitor := range []string{"a", "a", "b"} {
			if err := m.View(t.Context(), "ann", visitor); err != nil {
				t.Fatal(err)
			}
		}
		numbers := func(want Numbers) {
			t.Helper()
			if n, err := m.Numbers(t.Context(), "ann"); err != nil || n != want {
				t.Error(n, err)
			}
		}
		numbers(Numbers{Views: 2, Likes: 1})
		// Another server, or the same one after a restart, knows the visitors too.
		second := New(Config{DB: config.DB, Dialect: config.Dialect, TablePrefix: config.TablePrefix, Key: config.Key})
		if err := errors.Join(second.Init(), second.visits.Insert(t.Context(), visit{"old", "2020-01-01"})); err != nil {
			t.Fatal(err)
		}
		var all sync.WaitGroup
		for range 5 {
			all.Go(func() {
				if err := second.View(t.Context(), "ann", "a"); err != nil {
					t.Error(err)
				}
			})
		}
		all.Wait()
		numbers(Numbers{Views: 2, Likes: 1})
		if left, err := second.visits.Find(t.Context(), ""); err != nil || len(left) != 2 {
			t.Error("old visits stay: ", left, err)
		}

		png := "\x89PNG\r\n\x1a\n secret number 123"
		ask("ann", "Ann", 400)
		ask("ann", "Ann", 400, "<html>")
		ask("ann", "", 400, png)
		ask("ann", "Ann", 400, png, png, png, png)
		m.config.Least = map[string]int{"id_card": 3}
		ask("ann", "Ann", 400, png, png)
		sent := func(want bool) {
			t.Helper()
			if got, err := m.Sent(t.Context(), "ann"); err != nil || got != want {
				t.Error("sent: ", got, err)
			}
		}
		sent(false)
		ask("ann", "Ann", 200, png, png, png)
		sent(true)
		m.config.Least = nil
		ask("ann", "Ann", 200, png, png)
		ask("ann", "Ann", 200, png)
		if len(store.files) != 1 {
			t.Error("old documents stay: ", len(store.files))
		}
		for _, data := range store.files {
			if bytes.Contains(data, []byte("secret")) {
				t.Error("not encrypted")
			}
		}
		do("bob", "GET", "/admin", js, "", 403)
		do("bob", "GET", "/admin/ann/0", js, "", 403)
		if got := do("boss", "GET", "/admin?status=waiting", js, "", 200); !strings.Contains(got, `"files":1`) {
			t.Error(got)
		}
		m.config.Find = func(_ context.Context, text string) ([]string, error) {
			if text == "flower" {
				return []string{"ann", "nobody"}, nil
			}
			return nil, nil
		}
		m.config.Fill = func(_ context.Context, checks []Check) error { checks[0].Shop = "Flower shop"; return nil }
		for q, there := range map[string]bool{"AN": true, "ann": true, "flower": true, "%25": false, "xyz": false} {
			if got := do("boss", "GET", "/admin?status=waiting&q="+q, js, "", 200); strings.Contains(got, "Flower shop") != there {
				t.Error("search ", q, got)
			}
		}
		if got := do("boss", "GET", "/admin/ann/0", js, "", 200); got != png {
			t.Error(got)
		}
		do("boss", "GET", "/admin/ann/1", js, "", 404)
		do("boss", "PUT", "/admin/ann", js, `{"pass":false,"reason":"too dark"}`, 200)
		do("boss", "PUT", "/admin/ann", js, `{"pass":true}`, 400)
		do("boss", "GET", "/admin/ann/0", js, "", 404)
		if got := do("ann", "GET", "/check", js, "", 200); !strings.Contains(got, "too dark") {
			t.Error(got)
		}
		numbers(Numbers{Views: 2, Likes: 1})
		ask("ann", "Ann", 200, png)
		do("boss", "PUT", "/admin/ann", js, `{"pass":true}`, 200)
		numbers(Numbers{Views: 2, Likes: 1, Verified: true})
		ask("ann", "Ann", 400, png)
		if asked != 4 || len(store.files) != 0 || len(told) != 2 || told[1] != "ann passed " {
			t.Error(len(store.files), told)
		}
		ask("bob", "Bob", 200, png)
		if err := errors.Join(m.DeleteUser(t.Context(), "bob"), m.DeleteUser(t.Context(), "ann")); err != nil || len(store.files) != 0 {
			t.Error(err, len(store.files))
		}
		numbers(Numbers{})

		m.config.Keep = true
		ask("ann", "Ann", 200, png)
		do("boss", "PUT", "/admin/ann", js, `{"pass":true}`, 200)
		if got := do("boss", "GET", "/admin/ann/0", js, "", 200); got != png || strings.Contains(string(slices.Concat(slices.Collect(maps.Values(store.files))...)), "secret") {
			t.Error("the accepted document is lost or open")
		}
		do("bob", "GET", "/admin/ann/0", js, "", 403)
		do("boss", "PUT", "/admin/ann", js, `{"pass":false,"reason":"gone"}`, 200)
		if len(store.files) != 0 {
			t.Error("a refused document stays")
		}
		ask("ann", "Ann", 200, png)
		do("boss", "PUT", "/admin/ann", js, `{"pass":true}`, 200)
		if err := m.DeleteUser(t.Context(), "ann"); err != nil || len(store.files) != 0 {
			t.Error("a document stays after the user: ", err)
		}
	})
	if err := New(Config{DB: new(sql.DB), Store: &memory{}, Key: []byte("short")}).Init(); err == nil {
		t.Error("a short key")
	}
}
