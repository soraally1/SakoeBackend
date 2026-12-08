package handler

import (
	"net/http"

	"sakoebackend/internal/server"
)

// Handler is the entrypoint invoked by Vercel's Go runtime.
func Handler(w http.ResponseWriter, r *http.Request) {
	server.ServeVercel(w, r)
}
