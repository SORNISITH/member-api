# member-api: Likes, views and ID checks

**[Example](https://sornisith.github.io/example/member-api)**

Counts views and likes of people and shops, and gives a "verified" mark after you have looked at their ID document. Documents are encrypted and deleted after your decision, or kept with `Keep`. Works with SQLite, PostgreSQL and MySQL.

## Configuration

```go
members := memberapi.New(memberapi.Config{Router: r, Auth: auth, DB: db.DB, Dialect: string(db.Dialect), Store: fileapi.Disk{Dir: "./uploads"}, Key: key, Admin: perms.Require("members", "manage")})
err := members.Init()
```

### Config

| Field | Type | Default |
| --- | --- | --- |
| `DB` | `*sql.DB` | required |
| `Router` | `gin.IRouter` | none = no routes |
| `Auth` | `authapi.Authenticator` | required with `Router` |
| `Dialect` | `string` | `"sqlite"`, `"postgres"`, `"mysql"` |
| `TablePrefix` | `string` | `"nz_member_"` |
| `Prefix` | `string` | `"/api/members"` |
| `Store` | `Store` | none = no ID check; `fileapi.Disk`, `fileapi.S3FromEnv()` |
| `Key` | `[]byte` | required with `Store`: 32 bytes or more, encrypts the documents |
| `OldKeys` | `[][]byte` | none; keys from before, they still open documents |
| `Keep` | `bool` | `false` = deleted after the decision; `true` = accepted documents stay, encrypted, until `DeleteUser` |
| `Kinds` | `[]string` | `id_card`, `passport`, `business` |
| `Least` | `map[string]int` | 1 picture of each kind; `{"id_card": 3}`: front, back and face |
| `Exists` | `func(ctx, id string) (bool, error)` | everybody can get likes |
| `OnAsk` | `func(ctx, Check)` | none; tell the staff |
| `OnDecide` | `func(ctx, Check)` | none; tell the user |
| `Find` | `func(ctx, text string) ([]string, error)` | none; user IDs for the search of the admin, as shops with this name |
| `Fill` | `func(ctx, []Check) error` | none; sets `Shop` and `ShopState` in the list of the admin |
| `Admin` | `gin.HandlerFunc` | none = no admin routes |
| `Logger` | `*slog.Logger` | `slog.Default()` |

## Custom

```go
r.GET("/u/:id", func(c *gin.Context) {
	_ = members.View(c.Request.Context(), c.Param("id"), c.ClientIP()+c.Request.UserAgent()) // once a day for each visitor
	n, _ := members.Numbers(c.Request.Context(), c.Param("id"))
	c.JSON(200, n) // {"views": 2, "likes": 1, "verified": true}
})
authapi.Config{OnDelete: func(ctx context.Context, user authapi.User) error { return members.DeleteUser(ctx, user.ID) }}
```

## API

- `memberapi.New(config Config) *Module`, `(m *Module) Init() error`
- `Numbers(ctx, id) (Numbers, error)`: `Views`, `Likes`, `Verified`
- `View(ctx, id, visitor) error`
- `Like(ctx, userID, id, on) error`, `Liked(ctx, userID, id) (bool, error)`
- `Ask(ctx, userID, kind, name, files) (Check, error)`: 1 to 3 pictures or PDF files, 8 MB each
- `Check(ctx, userID) (Check, error)`, `Checks(ctx, status, page) ([]Check, error)`, `Search(ctx, text, status, page) ([]Check, error)`, `Document(ctx, userID, n) ([]byte, error)`
- `Decide(ctx, userID, pass, reason, by) (Check, error)`: deletes the documents, accepted ones stay with `Keep`
- `DeleteUser(ctx, userID) error`
- `memberapi.ErrNotFound`
- `Sent(ctx, userID) (bool, error)`: the documents wait or are accepted

## Endpoints

| Method | Path | Returns |
| --- | --- | --- |
| `GET` | `/api/members/likes/:id` | `{"likes": 1, "liked": false}` |
| `PUT` `DELETE` | `/api/members/likes/:id` | the same, after the change |
| `GET` | `/api/members/check` | `{"status": "waiting", "reason": "", "kinds": [], "keep": false}` |
| `POST` | `/api/members/check` form `kind`, `name`, 1 to 3 `file` | the same |
| `GET` | `/api/members/admin?status=waiting&q=&page=1` | admin: checks |
| `GET` | `/api/members/admin/:id/:n` | admin: a document, `n` from `0` |
| `PUT` | `/api/members/admin/:id` `{"pass": true, "reason": ""}` | admin: check |

## Limits

- A view needs one row for each visitor and day in `nz_member_visits`, as a hash; rows of old days are deleted. Set `Key`, so nobody can guess an address from the hash.
- New `Key`: put the old one in `OldKeys` until all waiting documents are decided; with `Keep` for as long as you keep documents.
- Lost `Key`: documents cannot be opened, ask for them again.
- Allow a request body of 25 MB for `POST /api/members/check`.
- Ask a lawyer how long you may keep names and pictures of ID documents in your country.
