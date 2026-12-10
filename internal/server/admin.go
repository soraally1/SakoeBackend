package server

import (
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type AdminHandler struct {
	db        *pgxpool.Pool
	jwtSecret []byte
}

type UpdateUserRequest struct {
	Role       *string `json:"role"`
	IsMerchant *bool   `json:"is_merchant"`
}

type AdminStats struct {
	TotalUsers    int64 `json:"total_users"`
	MerchantUsers int64 `json:"merchant_users"`
	AdminUsers    int64 `json:"admin_users"`
	UserAccounts  int64 `json:"user_accounts"`
}

type TopUpRequest struct {
	Amount        int64  `json:"amount"`
	PaymentMethod string `json:"payment_method"`
	ProofURL      string `json:"proof_url"`
}

func (h *AdminHandler) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		if !strings.HasPrefix(authorization, "Bearer ") {
			writeJSON(w, http.StatusUnauthorized, errorResponse{"authorization bearer token is required"})
			return
		}

		tokenString := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
		token, err := jwt.Parse(tokenString, func(token *jwt.Token) (any, error) {
			if token.Method != jwt.SigningMethodHS256 {
				return nil, jwt.ErrSignatureInvalid
			}
			return h.jwtSecret, nil
		})
		if err != nil || !token.Valid {
			writeJSON(w, http.StatusUnauthorized, errorResponse{"invalid or expired token"})
			return
		}

		claims, ok := token.Claims.(jwt.MapClaims)
		if !ok || claims["role"] != "ADMIN" {
			writeJSON(w, http.StatusForbidden, errorResponse{"admin access required"})
			return
		}

		next(w, r)
	}
}

func (h *AdminHandler) listUsers(w http.ResponseWriter, r *http.Request) {
	rows, err := h.db.Query(r.Context(), `
		SELECT id::text, username, email, role, is_merchant, balance,
		       created_at, updated_at, last_access_at
		FROM users
		ORDER BY created_at DESC
	`)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load users"})
		return
	}
	defer rows.Close()

	users := make([]map[string]any, 0)
	for rows.Next() {
		var id, username, email, role string
		var isMerchant bool
		var balance int64
		var createdAt, updatedAt any
		var lastAccessAt any
		if err := rows.Scan(&id, &username, &email, &role, &isMerchant, &balance,
			&createdAt, &updatedAt, &lastAccessAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read users"})
			return
		}
		users = append(users, map[string]any{
			"id": id, "username": username, "email": email, "role": role,
			"is_merchant": isMerchant, "balance": balance,
			"created_at": createdAt, "updated_at": updatedAt,
			"last_access_at": lastAccessAt,
		})
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read users"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"users": users})
}

func (h *AdminHandler) getUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var user map[string]any
	var userID, username, email, role string
	var isMerchant bool
	var balance int64
	var createdAt, updatedAt, lastAccessAt any

	err := h.db.QueryRow(r.Context(), `
		SELECT id::text, username, email, role, is_merchant, balance,
		       created_at, updated_at, last_access_at
		FROM users WHERE id = $1
	`, id).Scan(&userID, &username, &email, &role, &isMerchant, &balance,
		&createdAt, &updatedAt, &lastAccessAt)
	if err != nil {
		writeJSON(w, http.StatusNotFound, errorResponse{"user not found"})
		return
	}

	user = map[string]any{
		"id": userID, "username": username, "email": email, "role": role,
		"is_merchant": isMerchant, "balance": balance,
		"created_at": createdAt, "updated_at": updatedAt,
		"last_access_at": lastAccessAt,
	}
	writeJSON(w, http.StatusOK, user)
}

func (h *AdminHandler) updateUser(w http.ResponseWriter, r *http.Request) {
	var req UpdateUserRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if req.Role == nil && req.IsMerchant == nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{"role or is_merchant is required"})
		return
	}

	id := r.PathValue("id")
	if req.Role != nil {
		role := strings.ToUpper(strings.TrimSpace(*req.Role))
		if role != "USER" && role != "MERCHANT" && role != "ADMIN" {
			writeJSON(w, http.StatusBadRequest, errorResponse{"role must be USER, MERCHANT, or ADMIN"})
			return
		}
		if _, err := h.db.Exec(r.Context(), `
			UPDATE users SET role = $1, updated_at = CURRENT_TIMESTAMP WHERE id = $2
		`, role, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update user role"})
			return
		}
	}
	if req.IsMerchant != nil {
		if _, err := h.db.Exec(r.Context(), `
			UPDATE users SET is_merchant = $1, updated_at = CURRENT_TIMESTAMP WHERE id = $2
		`, *req.IsMerchant, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update merchant status"})
			return
		}
	}

	h.getUser(w, r)
}

func (h *AdminHandler) deleteUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	result, err := h.db.Exec(r.Context(), `DELETE FROM users WHERE id = $1`, id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to delete user"})
		return
	}
	if result.RowsAffected() == 0 {
		writeJSON(w, http.StatusNotFound, errorResponse{"user not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (h *AdminHandler) topUp(w http.ResponseWriter, r *http.Request) {
	var req TopUpRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if req.Amount <= 0 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"amount must be greater than zero"})
		return
	}

	identifier := strings.TrimSpace(r.PathValue("id"))
	paymentMethod := strings.TrimSpace(req.PaymentMethod)
	proofURL := strings.TrimSpace(req.ProofURL)

	tx, err := h.db.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to start top-up"})
		return
	}
	defer tx.Rollback(r.Context())

	var targetID, username, email, role string
	var balanceBefore, balanceAfter int64
	var isMerchant bool
	if err := tx.QueryRow(r.Context(), `
		SELECT id::text, username, email, role, is_merchant, balance
		FROM users
		WHERE id::text = $1 OR LOWER(username) = LOWER($1) OR LOWER(email) = LOWER($1)
		FOR UPDATE
	`, identifier).Scan(&targetID, &username, &email, &role, &isMerchant, &balanceBefore); err != nil {
		writeJSON(w, http.StatusNotFound, errorResponse{"user not found"})
		return
	}

	if req.Amount > 9223372036854775807-balanceBefore {
		writeJSON(w, http.StatusBadRequest, errorResponse{"top-up amount exceeds the maximum balance"})
		return
	}
	balanceAfter = balanceBefore + req.Amount

	if _, err := tx.Exec(r.Context(), `
		UPDATE users
		SET balance = $1, updated_at = CURRENT_TIMESTAMP
		WHERE id = $2
	`, balanceAfter, targetID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update balance"})
		return
	}

	adminID := ""
	if authorization := r.Header.Get("Authorization"); strings.HasPrefix(authorization, "Bearer ") {
		tokenString := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
		if token, err := jwt.Parse(tokenString, func(token *jwt.Token) (any, error) {
			return h.jwtSecret, nil
		}); err == nil && token.Valid {
			if claims, ok := token.Claims.(jwt.MapClaims); ok {
				adminID, _ = claims["sub"].(string)
			}
		}
	}

	var adminUUID any
	if adminID == "" {
		adminUUID = nil
	} else {
		adminUUID = adminID
	}

	if _, err := tx.Exec(r.Context(), `
		INSERT INTO update_saldo (user_id, admin_id, payment_method, proof_url, amount, balance_before, balance_after)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, targetID, adminUUID, paymentMethod, proofURL, req.Amount, balanceBefore, balanceAfter); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to record top-up"})
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to commit top-up"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "success",
		"user": map[string]any{
			"id": targetID, "username": username, "email": email, "role": role,
			"is_merchant": isMerchant,
		},
		"amount":         req.Amount,
		"balance_before": balanceBefore,
		"balance_after":  balanceAfter,
	})
}

func (h *AdminHandler) stats(w http.ResponseWriter, r *http.Request) {
	var stats AdminStats
	err := h.db.QueryRow(r.Context(), `
		SELECT
			COUNT(*)::bigint,
			COUNT(*) FILTER (WHERE is_merchant)::bigint,
			COUNT(*) FILTER (WHERE role = 'ADMIN')::bigint,
			COUNT(*) FILTER (WHERE role = 'USER')::bigint
		FROM users
	`).Scan(&stats.TotalUsers, &stats.MerchantUsers, &stats.AdminUsers, &stats.UserAccounts)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load admin stats"})
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (h *AdminHandler) listTopUps(w http.ResponseWriter, r *http.Request) {
	rows, err := h.db.Query(r.Context(), `
		SELECT
			s.adjustment_id::text,
			s.user_id::text,
			u.username AS user_username,
			u.email AS user_email,
			COALESCE(a.username, 'System') AS admin_username,
			COALESCE(s.payment_method, ''),
			COALESCE(s.proof_url, ''),
			s.amount,
			s.balance_before,
			s.balance_after,
			s.created_at
		FROM update_saldo s
		JOIN users u ON s.user_id = u.id
		LEFT JOIN users a ON s.admin_id = a.id
		ORDER BY s.created_at DESC
	`)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load top-up history"})
		return
	}
	defer rows.Close()

	topups := make([]map[string]any, 0)
	for rows.Next() {
		var adjID, userID, userUsername, userEmail, adminUsername, paymentMethod, proofURL string
		var amount, balanceBefore, balanceAfter int64
		var createdAt any
		if err := rows.Scan(
			&adjID, &userID, &userUsername, &userEmail, &adminUsername,
			&paymentMethod, &proofURL, &amount, &balanceBefore, &balanceAfter, &createdAt,
		); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read top-up history"})
			return
		}
		topups = append(topups, map[string]any{
			"adjustment_id":  adjID,
			"user_id":        userID,
			"user_username":  userUsername,
			"user_email":     userEmail,
			"admin_username": adminUsername,
			"payment_method": paymentMethod,
			"proof_url":      proofURL,
			"amount":         amount,
			"balance_before": balanceBefore,
			"balance_after":  balanceAfter,
			"created_at":     createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read top-up history"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"topups": topups})
}