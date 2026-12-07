package main

import (
	"context"
	"database/sql"
	"embed"
	"net/http"
	"strconv"
)

//go:embed web/index.html web/files.css web/files.js web/vue.runtime.global.prod.js web/VUE-LICENSE.txt
var webFiles embed.FS

func webFileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /files", serveWebAsset("index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET /share/{token}", serveWebAsset("index.html", "text/html; charset=utf-8"))
	for _, file := range []struct{ name, media string }{
		{"files.css", "text/css; charset=utf-8"},
		{"files.js", "text/javascript; charset=utf-8"},
		{"vue.runtime.global.prod.js", "text/javascript; charset=utf-8"},
		{"VUE-LICENSE.txt", "text/plain; charset=utf-8"},
	} {
		mux.HandleFunc("GET /files/assets/"+file.name, serveWebAsset(file.name, file.media))
	}
}

func serveWebAsset(name, media string) http.HandlerFunc {
	body, err := webFiles.ReadFile("web/" + name)
	if err != nil {
		panic(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", media)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src blob:; media-src blob:; frame-src blob:; frame-ancestors 'none'; form-action 'self'; base-uri 'none'")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}
}

type webResource struct {
	ID         string `json:"id"`
	Permission int    `json:"permission"`
}

func (s *state) listWebResources(w http.ResponseWriter, r *http.Request) {
	s.transaction(w, r, func(ctx context.Context, tx *sql.Tx, user account, _ *http.Request) (reply, error) {
		rows, err := tx.QueryContext(ctx, `SELECT resource,MAX(permission) FROM (
			SELECT resource,permission FROM user_grants WHERE user_id=?
			UNION ALL SELECT g.resource,g.permission FROM group_grants g JOIN group_members m ON m.group_id=g.group_id
			WHERE m.user_id=?) GROUP BY resource HAVING MAX(permission)>0 ORDER BY resource`, user.ID, user.ID)
		if err != nil {
			return reply{}, err
		}
		defer rows.Close()
		resources := []webResource{{ID: "personal:" + strconv.FormatInt(user.ID, 10), Permission: 3}}
		for rows.Next() {
			var resource webResource
			if err := rows.Scan(&resource.ID, &resource.Permission); err != nil {
				return reply{}, err
			}
			resources = append(resources, resource)
		}
		return reply{http.StatusOK, resources}, rows.Err()
	}, true, false)
}
