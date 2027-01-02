package memberapi

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// mount [Private]: adds the routes.
func (m *Module) mount() {
	c := m.config
	r := c.Router.Group(c.Prefix)
	r.GET("/likes/:id", m.handleLikes)
	r.PUT("/likes/:id", c.Auth.RequireAuth(), m.handleLike)
	r.DELETE("/likes/:id", c.Auth.RequireAuth(), m.handleLike)
	if c.Store == nil {
		return
	}
	r.GET("/check", c.Auth.RequireAuth(), m.handleCheck)
	r.POST("/check", c.Auth.RequireAuth(), m.handleAsk)
	if c.Admin != nil {
		admin := r.Group("/admin", c.Auth.RequireAuth(), c.Admin)
		admin.GET("", m.handleAll)
		admin.PUT("/:id", m.handleDecide)
		admin.GET("/:id/:n", m.handleDocument)
	}
}

// answer [Private]: writes the value, or the error.
func (m *Module) answer(c *gin.Context, value any, err error) {
	c.Header("Cache-Control", "no-store")
	var refused *Error
	switch {
	case errors.As(err, &refused):
		c.JSON(refused.Status, gin.H{"error": refused.Message})
	case err != nil:
		m.config.Logger.Error("member-api: "+c.Request.Method+" "+c.FullPath(), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "something went wrong, try again"})
	default:
		c.JSON(http.StatusOK, value)
	}
}

// likesOf [Private]: the likes of a member and whether this user is one of them.
func (m *Module) likesOf(c *gin.Context, userID, id string) (gin.H, error) {
	n, err := m.count(c.Request.Context(), id)
	if err != nil || userID == "" {
		return gin.H{"likes": n, "liked": false}, err
	}
	liked, err := m.Liked(c.Request.Context(), userID, id)
	return gin.H{"likes": n, "liked": liked}, err
}

// handleLikes [Route]: GET /api/members/likes/:id
func (m *Module) handleLikes(c *gin.Context) {
	user, _ := m.config.Auth.CurrentUser(c)
	out, err := m.likesOf(c, user.ID, c.Param("id"))
	m.answer(c, out, err)
}

// handleLike [Route]: PUT DELETE /api/members/likes/:id
func (m *Module) handleLike(c *gin.Context) {
	user, _ := m.config.Auth.CurrentUser(c)
	err := m.Like(c.Request.Context(), user.ID, c.Param("id"), c.Request.Method == http.MethodPut)
	out := gin.H{}
	if err == nil {
		out, err = m.likesOf(c, user.ID, c.Param("id"))
	}
	m.answer(c, out, err)
}

// handleCheck [Route]: GET /api/members/check, {"status": ""} without a request
func (m *Module) handleCheck(c *gin.Context) {
	user, _ := m.config.Auth.CurrentUser(c)
	check, err := m.Check(c.Request.Context(), user.ID)
	if errors.Is(err, ErrNotFound) {
		err = nil
	}
	m.answer(c, gin.H{"status": check.Status, "reason": check.Reason, "kinds": m.config.Kinds, "keep": m.config.Keep}, err)
}

// handleAsk [Route]: POST /api/members/check, a form with kind, name and 1 to 3 times file
func (m *Module) handleAsk(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxFiles*maxSize+1<<20)
	form, err := c.Request.MultipartReader()
	if err != nil {
		m.answer(c, nil, refuse("send a form with pictures"))
		return
	}
	// In memory, so an open document is never written to a temporary file.
	var kind, name string
	var files [][]byte
	for {
		part, err := form.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			m.answer(c, nil, refuse("the upload stopped or is too big"))
			return
		}
		data, err := io.ReadAll(io.LimitReader(part, maxSize+1))
		if err != nil {
			m.answer(c, nil, refuse("the upload stopped or is too big"))
			return
		}
		switch part.FormName() {
		case "kind":
			kind = string(data[:min(len(data), 100)])
		case "name":
			name = string(data[:min(len(data), 1000)])
		case "file":
			if len(data) > 0 {
				files = append(files, data)
			}
		}
		if len(files) > maxFiles {
			break
		}
	}
	user, _ := m.config.Auth.CurrentUser(c)
	check, err := m.Ask(c.Request.Context(), user.ID, kind, name, files)
	m.answer(c, gin.H{"status": check.Status, "reason": check.Reason, "kinds": m.config.Kinds, "keep": m.config.Keep}, err)
}

// handleAll [Route]: GET /api/members/admin?status=waiting&q=ann&page=1
func (m *Module) handleAll(c *gin.Context) {
	page, _ := strconv.Atoi(c.Query("page"))
	list, err := m.Search(c.Request.Context(), c.Query("q"), c.Query("status"), page)
	m.answer(c, list, err)
}

// handleDocument [Route]: GET /api/members/admin/:id/:n
func (m *Module) handleDocument(c *gin.Context) {
	n, err := strconv.Atoi(c.Param("n"))
	if err != nil {
		n = -1
	}
	data, err := m.Document(c.Request.Context(), c.Param("id"), n)
	if err != nil {
		m.answer(c, nil, err)
		return
	}
	user, _ := m.config.Auth.CurrentUser(c)
	m.config.Logger.Info("member-api: a document was opened", "member", c.Param("id"), "by", user.ID)
	c.Header("Cache-Control", "no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Disposition", "inline")
	c.Data(http.StatusOK, typeOf(data), data)
}

// handleDecide [Route]: PUT /api/members/admin/:id {"pass": true, "reason": ""}
func (m *Module) handleDecide(c *gin.Context) {
	var in struct {
		Pass   bool
		Reason string
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<16)
	if err := c.ShouldBindJSON(&in); err != nil {
		m.answer(c, nil, refuse("invalid JSON body"))
		return
	}
	user, _ := m.config.Auth.CurrentUser(c)
	check, err := m.Decide(c.Request.Context(), c.Param("id"), in.Pass, strings.TrimSpace(in.Reason), user.ID)
	m.answer(c, check, err)
}
