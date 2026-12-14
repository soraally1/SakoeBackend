package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	initMu            sync.Mutex
	cachedAuthHandler http.Handler
)

// NewHandler constructs the HTTP router and CORS middleware for SakoeBackend.
func NewHandler(pool *pgxpool.Pool, jwtSecret []byte) http.Handler {
	auth := &AuthHandler{
		db:        pool,
		jwtSecret: jwtSecret,
	}
	admin := &AdminHandler{
		db:        pool,
		jwtSecret: jwtSecret,
	}
	payments := &PaymentHandler{
		db:        pool,
		jwtSecret: jwtSecret,
	}
	qr := &QRHandler{
		db: pool,
	}
	splitBills := &SplitBillHandler{
		db: pool,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", rootHandler)
	mux.HandleFunc("GET /api/health", healthHandler)
	mux.HandleFunc("POST /api/auth/register", auth.register)
	mux.HandleFunc("POST /api/auth/register/request-otp", auth.requestRegisterOTP)
	mux.HandleFunc("POST /api/auth/register/verify-otp", auth.verifyRegisterOTP)
	mux.HandleFunc("POST /api/auth/login", auth.login)
	mux.HandleFunc("GET /api/auth/me", payments.requireAuth(auth.me))
	mux.HandleFunc("POST /api/auth/change-password", payments.requireAuth(auth.changePassword))
	mux.HandleFunc("POST /api/auth/reset-password/request", auth.requestPasswordReset)
	mux.HandleFunc("POST /api/auth/reset-password/verify", auth.verifyPasswordResetOTP)
	mux.HandleFunc("POST /api/auth/reset-password/confirm", auth.confirmPasswordReset)
	mux.HandleFunc("GET /api/users/lookup", payments.requireAuth(payments.lookupUser))
	mux.HandleFunc("POST /api/payments", payments.requireAuth(payments.create))
	mux.HandleFunc("GET /api/payments/history", payments.requireAuth(payments.history))
	mux.HandleFunc("POST /api/qr", payments.requireAuth(qr.create))
	mux.HandleFunc("GET /api/qr", payments.requireAuth(qr.listMine))
	mux.HandleFunc("GET /api/qr/{token}", payments.requireAuth(qr.resolve))
	mux.HandleFunc("POST /api/qr/{token}/pay", payments.requireAuth(qr.pay))
	mux.HandleFunc("POST /api/split-bills", payments.requireAuth(splitBills.create))
	mux.HandleFunc("GET /api/split-bills", payments.requireAuth(splitBills.list))
	mux.HandleFunc("GET /api/split-bills/invites", payments.requireAuth(splitBills.listInvites))
	mux.HandleFunc("GET /api/split-bills/{id}", payments.requireAuth(splitBills.getByID))
	mux.HandleFunc("POST /api/split-bills/{id}/respond", payments.requireAuth(splitBills.respond))
	mux.HandleFunc("POST /api/split-bills/{id}/pay", payments.requireAuth(splitBills.payShare))
	mux.HandleFunc("GET /api/admin/stats", admin.requireAdmin(admin.stats))
	mux.HandleFunc("GET /api/admin/topups", admin.requireAdmin(admin.listTopUps))
	mux.HandleFunc("GET /api/admin/users", admin.requireAdmin(admin.listUsers))
	mux.HandleFunc("GET /api/admin/users/{id}", admin.requireAdmin(admin.getUser))
	mux.HandleFunc("GET /api/admin/users/{id}/transactions", admin.requireAdmin(admin.userTransactions))
	mux.HandleFunc("PATCH /api/admin/users/{id}", admin.requireAdmin(admin.updateUser))
	mux.HandleFunc("POST /api/admin/users/{id}/topup", admin.requireAdmin(admin.topUp))
	mux.HandleFunc("DELETE /api/admin/users/{id}", admin.requireAdmin(admin.deleteUser))

	return withCORS(mux)
}

// ServeVercel handles incoming serverless requests on Vercel, lazily initializing
// the database pool and schema once per warm container.
func ServeVercel(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCORSHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/" {
		setCORSHeaders(w)
		rootHandler(w, r)
		return
	}

	if r.Method == http.MethodGet && r.URL.Path == "/api/health" {
		setCORSHeaders(w)
		healthHandler(w, r)
		return
	}

	handler, err := getOrInitHandler()
	if err != nil {
		log.Printf("Vercel handler initialization failed: %v", err)
		setCORSHeaders(w)
		writeJSON(w, http.StatusInternalServerError, errorResponse{err.Error()})
		return
	}

	handler.ServeHTTP(w, r)
}

func getOrInitHandler() (http.Handler, error) {
	initMu.Lock()
	defer initMu.Unlock()

	if cachedAuthHandler != nil {
		return cachedAuthHandler, nil
	}

	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return nil, errors.New("DATABASE_URL is not configured")
	}
	jwtSecret := os.Getenv("JWT_SECRET")
	if jwtSecret == "" {
		return nil, errors.New("JWT_SECRET is not configured")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := NewPool(ctx, databaseURL)
	if err != nil {
		log.Printf("database connection failed: %v", err)
		return nil, errors.New("failed to connect to database")
	}

	if err := EnsureSchema(ctx, pool); err != nil {
		log.Printf("database schema initialization failed: %v", err)
		pool.Close()
		return nil, errors.New("failed to prepare database schema")
	}

	cachedAuthHandler = NewHandler(pool, []byte(jwtSecret))
	return cachedAuthHandler, nil
}

func rootHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"service": "sakoe-backend",
		"status":  "ok",
	})
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func setCORSHeaders(w http.ResponseWriter) {
	origin := os.Getenv("CORS_ORIGIN")
	if origin == "" {
		origin = "*"
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setCORSHeaders(w)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
