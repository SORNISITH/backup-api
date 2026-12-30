// Demo of backup-api: go run ./example, then open http://127.0.0.1:8101
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"html/template"
	"log"
	"net/http"
	"os"
	"path/filepath"

	backupapi "github.com/SORNISITH/backup-api"
	themeui "github.com/SORNISITH/theme-ui"
	"github.com/gin-gonic/gin"
	_ "modernc.org/sqlite"
)

//go:embed index.html
var pageText string

var page = template.Must(template.New("page").Parse(pageText))

// check [Private]: stops the demo on a setup error.
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	dir, err := os.MkdirTemp("", "backup-api-example-*")
	check(err)
	defer os.RemoveAll(dir)
	db, err := sql.Open("sqlite", ":memory:")
	check(err)
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE notes (id INTEGER PRIMARY KEY, text TEXT);
		INSERT INTO notes (text) VALUES ('hello'), ('world');`)
	check(err)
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
	backup := backupapi.New(backupapi.Config{DB: db, Dialect: "sqlite", Dir: dir, Name: "demo", Keep: 3})
	check(backup.Init())
	check(backup.Run(context.Background()))
	r.GET("/api/backups", func(c *gin.Context) {
		files, err := backup.List()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		type item struct {
			Name string `json:"name"`
			Size int64  `json:"size"`
		}
		items := []item{}
		for _, file := range files {
			info, err := os.Stat(file)
			if err == nil {
				items = append(items, item{Name: filepath.Base(file), Size: info.Size()})
			}
		}
		c.JSON(http.StatusOK, items)
	})
	r.POST("/api/backups", func(c *gin.Context) {
		if err := backup.Run(c.Request.Context()); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	check(r.Run("127.0.0.1:8101"))
}
