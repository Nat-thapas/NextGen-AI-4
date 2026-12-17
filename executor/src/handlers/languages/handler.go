// Package languages lists the languages the executor runs and their versions:
//
//	GET /languages         every language
//	GET /languages/{name}  one language
package languages

import (
	"net/http"

	"nextgen-ai-executor/executor/src/utils/response"
)

// Language is a language and the versions a request may ask for.
type Language struct {
	Name     string   `json:"name"`
	Versions []string `json:"versions"`
}

func Register(mux *http.ServeMux, languages []Language) {
	mux.HandleFunc("GET /languages", func(w http.ResponseWriter, r *http.Request) {
		response.JSON(w, r, http.StatusOK, map[string]any{"languages": languages})
	})
	mux.HandleFunc("GET /languages/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		for _, l := range languages {
			if l.Name == name {
				response.JSON(w, r, http.StatusOK, l)
				return
			}
		}
		response.Error(w, r, http.StatusNotFound, "unknown language")
	})
}
