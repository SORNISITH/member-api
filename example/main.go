// Demo of member-api: go run ./example, then open http://127.0.0.1:8092
package main

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"

	authapi "github.com/SORNISITH/auth-api"
	memberapi "github.com/SORNISITH/member-api"
	themeui "github.com/SORNISITH/theme-ui"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var pageText string

var page = template.Must(template.New("page").Parse(pageText))

// demoAuth [Private]: everyone is the user "demo", never use it in a real app.
type demoAuth struct{}

func (demoAuth) CurrentUser(*gin.Context) (authapi.User, bool) {
	return authapi.User{ID: "demo", Email: "demo@example.com"}, true
}
func (demoAuth) InjectUser() gin.HandlerFunc  { return func(*gin.Context) {} }
func (demoAuth) RequireAuth() gin.HandlerFunc { return func(*gin.Context) {} }

// memStore [Private]: in-memory document store for member-api.
type memStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (s *memStore) Save(_ context.Context, id string, content io.Reader) error {
	b, err := io.ReadAll(content)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[id] = b
	return nil
}

func (s *memStore) Open(_ context.Context, id string) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s *memStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, id)
	return nil
}

// check [Private]: stops the demo on a setup error.
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	db, err := sql.Open("sqlite", ":memory:")
	check(err)
	db.SetMaxOpenConns(1)
	r := gin.New()
	check(themeui.New(themeui.Config{Router: r, Pick: func(c *gin.Context) themeui.Theme {
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		return theme
	}}).Init())
	r.GET("/", func(c *gin.Context) {
		if name, set := c.GetQuery("theme"); set {
			if theme, ok := themeui.Find(name); ok {
				c.SetCookie("theme", theme.Name, 0, "/", "", false, true)
			} else {
				c.SetCookie("theme", "", -1, "/", "", false, true)
			}
			c.Redirect(http.StatusSeeOther, "/")
			return
		}
		name, _ := c.Cookie("theme")
		theme, _ := themeui.Find(name)
		c.Header("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(c.Writer, gin.H{"Themes": themeui.Themes, "Theme": theme}); err != nil {
			log.Print(err)
		}
	})

	members := memberapi.New(memberapi.Config{
		Router: r, Auth: demoAuth{}, DB: db, Dialect: "sqlite",
		Store: &memStore{data: map[string][]byte{}},
		Key:   []byte(strings.Repeat("member-demo-key-", 2)),
		Admin: func(*gin.Context) {},
	})
	check(members.Init())
	r.GET("/demo/numbers", func(c *gin.Context) {
		members.View(c.Request.Context(), "shop-1", "visitor-1")
		n, err := members.Numbers(c.Request.Context(), "shop-1")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, n)
	})
	check(r.Run("127.0.0.1:8092"))
}
