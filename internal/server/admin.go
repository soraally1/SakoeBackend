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
	TotalUsers     int64 `json:"total_users"`
	MerchantUsers  int64 `json:"merchant_users"`
	AdminUsers     int64 `json:"admin_users"`
	UserAccounts   int64 `json:"user_accounts"`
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
		SELECT user_id::text, COALESCE(sakoe_number, ''), username, email, role, is_merchant, balance,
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
		var id, sakoeNumber, username, email, role string
		var isMerchant bool
		var balance int64
		var createdAt, updatedAt any
		var lastAccessAt any
		if err := rows.Scan(&id, &sakoeNumber, &username, &email, &role, &isMerchant, &balance,
			&createdAt, &updatedAt, &lastAccessAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read users"})
			return
		}
		users = append(users, map[string]any{
			"id": id, "sakoe_number": sakoeNumber, "username": username, "email": email, "role": role,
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
	var userID, sakoeNumber, username, email, role string
	var isMerchant bool
	var balance int64
	var createdAt, updatedAt, lastAccessAt any

	err := h.db.QueryRow(r.Context(), `
		SELECT user_id::text, COALESCE(sakoe_number, ''), username, email, role, is_merchant, balance,
		       created_at, updated_at, last_access_at
		FROM users WHERE user_id::text = $1 OR sakoe_number = $1
	`, id).Scan(&userID, &sakoeNumber, &username, &email, &role, &isMerchant, &balance,
		&createdAt, &updatedAt, &lastAccessAt)
	if err != nil {
		writeJSON(w, http.StatusNotFound, errorResponse{"user not found"})
		return
	}

	user = map[string]any{
		"id": userID, "sakoe_number": sakoeNumber, "username": username, "email": email, "role": role,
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
			UPDATE users SET role = $1, updated_at = CURRENT_TIMESTAMP WHERE user_id = $2
		`, role, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update user role"})
			return
		}
	}
	if req.IsMerchant != nil {
		if _, err := h.db.Exec(r.Context(), `
			UPDATE users SET is_merchant = $1, updated_at = CURRENT_TIMESTAMP WHERE user_id = $2
		`, *req.IsMerchant, id); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update merchant status"})
			return
		}
	}

	h.getUser(w, r)
}

func (h *AdminHandler) deleteUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	result, err := h.db.Exec(r.Context(), `DELETE FROM users WHERE user_id = $1`, id)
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

	id := r.PathValue("id")
	paymentMethod := strings.TrimSpace(req.PaymentMethod)
	proofURL := strings.TrimSpace(req.ProofURL)

	tx, err := h.db.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to start top-up"})
		return
	}
	defer tx.Rollback(r.Context())

	var balanceBefore, balanceAfter int64
	var targetUserID, username, email, role string
	var isMerchant bool
	if err := tx.QueryRow(r.Context(), `
		SELECT user_id::text, username, email, role, is_merchant, balance
		FROM users
		WHERE user_id::text = $1 OR sakoe_number = $1
		FOR UPDATE
	`, id).Scan(&targetUserID, &username, &email, &role, &isMerchant, &balanceBefore); err != nil {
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
		WHERE user_id = $2
	`, balanceAfter, targetUserID); err != nil {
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
	`, targetUserID, adminUUID, paymentMethod, proofURL, req.Amount, balanceBefore, balanceAfter); err != nil {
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
			"id": id, "username": username, "email": email, "role": role,
			"is_merchant": isMerchant,
		},
		"amount": req.Amount,
		"balance_before": balanceBefore,
		"balance_after": balanceAfter,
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
		SELECT s.adjustment_id::text, s.user_id::text, COALESCE(u.sakoe_number, ''), u.username,
		       s.amount, s.created_at
		FROM update_saldo s
		JOIN users u ON u.user_id = s.user_id
		ORDER BY s.created_at DESC
		LIMIT 200
	`)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load top-up history"})
		return
	}
	defer rows.Close()

	topups := make([]map[string]any, 0)
	for rows.Next() {
		var id, userID, sakoeNumber, username string
		var amount int64
		var createdAt any
		if err := rows.Scan(&id, &userID, &sakoeNumber, &username, &amount, &createdAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read top-up history"})
			return
		}
		topups = append(topups, map[string]any{
			"id":           id,
			"user_id":      userID,
			"sakoe_number": sakoeNumber,
			"username":     username,
			"amount":       amount,
			"created_at":   createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read top-up history"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"topups": topups})
}

func (h *AdminHandler) userTransactions(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var targetUserID string
	if err := h.db.QueryRow(r.Context(), `
		SELECT user_id::text FROM users WHERE user_id::text = $1 OR sakoe_number = $1
	`, id).Scan(&targetUserID); err != nil {
		writeJSON(w, http.StatusNotFound, errorResponse{"user not found"})
		return
	}

	rows, err := h.db.Query(r.Context(), `
		SELECT t.transaction_id::text, t.type, t.receiver_id::text, COALESCE(ru.sakoe_number, ''),
		       t.amount, t.created_at
		FROM transactions t
		LEFT JOIN users ru ON ru.user_id = t.receiver_id
		WHERE t.sender_id = $1 OR t.receiver_id = $1
		ORDER BY t.created_at DESC
		LIMIT 100
	`, targetUserID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load user transactions"})
		return
	}
	defer rows.Close()

	txs := make([]map[string]any, 0)
	for rows.Next() {
		var txID, txType, receiverID, receiverSakoeNumber string
		var amount int64
		var createdAt any
		if err := rows.Scan(&txID, &txType, &receiverID, &receiverSakoeNumber, &amount, &createdAt); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read user transactions"})
			return
		}
		txs = append(txs, map[string]any{
			"id":                    txID,
			"type":                  txType,
			"receiver_id":           receiverID,
			"receiver_sakoe_number": receiverSakoeNumber,
			"amount":                amount,
			"created_at":            createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read user transactions"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"transactions": txs})
}
