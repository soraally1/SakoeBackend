package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type PaymentHandler struct {
	db        *pgxpool.Pool
	jwtSecret []byte
}

type paymentUserIDKey struct{}

type CreatePaymentRequest struct {
	ReceiverID       string `json:"receiver_id"`
	ReceiverUsername string `json:"receiver_username"`
	Email            string `json:"email"`
	Amount           int64  `json:"amount"`
	Note             string `json:"note"`
	IdempotencyKey   string `json:"idempotency_key"`
}

type Payment struct {
	ID         string    `json:"id"`
	SenderID   string    `json:"sender_id"`
	ReceiverID string    `json:"receiver_id"`
	Amount     int64     `json:"amount"`
	Type       string    `json:"type"`
	Note       string    `json:"note,omitempty"`
	Status     string    `json:"status"`
	QRID       string    `json:"qr_id,omitempty"`
	SplitID    string    `json:"split_id,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	Direction  string    `json:"direction,omitempty"`
}

func (h *PaymentHandler) requireAuth(next http.HandlerFunc) http.HandlerFunc {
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
		if !ok {
			writeJSON(w, http.StatusUnauthorized, errorResponse{"invalid or expired token"})
			return
		}
		userID, ok := claims["sub"].(string)
		if !ok || strings.TrimSpace(userID) == "" {
			writeJSON(w, http.StatusUnauthorized, errorResponse{"token subject is missing"})
			return
		}

		ctx := context.WithValue(r.Context(), paymentUserIDKey{}, strings.ToLower(userID))
		next(w, r.WithContext(ctx))
	}
}

func (h *PaymentHandler) create(w http.ResponseWriter, r *http.Request) {
	var req CreatePaymentRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if req.Amount <= 0 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"amount must be greater than zero"})
		return
	}

	req.ReceiverID = strings.ToLower(strings.TrimSpace(req.ReceiverID))
	req.ReceiverUsername = strings.TrimSpace(req.ReceiverUsername)
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	req.Note = strings.TrimSpace(req.Note)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	selectorCount := 0
	for _, selector := range []string{req.ReceiverID, req.ReceiverUsername, req.Email} {
		if selector != "" {
			selectorCount++
		}
	}
	if selectorCount != 1 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"provide exactly one of receiver_id, receiver_username, or email"})
		return
	}

	senderID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to start payment"})
		return
	}
	defer tx.Rollback(ctx)

	if req.IdempotencyKey != "" {
		var existing Payment
		err := tx.QueryRow(ctx, `
			SELECT transaction_id::text, sender_id::text, receiver_id::text, amount, type,
			       COALESCE(note, ''), status, created_at
			FROM transactions
			WHERE idempotency_key = $1 AND sender_id::text = $2
		`, req.IdempotencyKey, senderID).Scan(
			&existing.ID, &existing.SenderID, &existing.ReceiverID, &existing.Amount,
			&existing.Type, &existing.Note, &existing.Status, &existing.CreatedAt,
		)
		if err == nil {
			var currentBalance int64
			_ = tx.QueryRow(ctx, `SELECT balance FROM users WHERE user_id::text = $1`, senderID).Scan(&currentBalance)
			writeJSON(w, http.StatusOK, map[string]any{
				"payment":        existing,
				"sender_balance": currentBalance,
			})
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to verify idempotency key"})
			return
		}
	}

	receiverSelector := req.ReceiverID
	receiverWhere := "(user_id::text = $1 OR sakoe_number = $1)"
	if req.ReceiverUsername != "" {
		receiverSelector = req.ReceiverUsername
		receiverWhere = "username = $1"
	} else if req.Email != "" {
		receiverSelector = req.Email
		receiverWhere = "email = $1"
	}

	var receiverID string
	if err := tx.QueryRow(ctx, `
		SELECT user_id::text
		FROM users
		WHERE `+receiverWhere+`
	`, receiverSelector).Scan(&receiverID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, errorResponse{"receiver not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to find receiver"})
		return
	}
	if receiverID == senderID {
		writeJSON(w, http.StatusBadRequest, errorResponse{"cannot send a payment to yourself"})
		return
	}

	balances := make(map[string]int64, 2)
	rows, err := tx.Query(ctx, `
		SELECT user_id::text, balance
		FROM users
		WHERE user_id::text = $1 OR user_id::text = $2
		ORDER BY user_id
		FOR UPDATE
	`, senderID, receiverID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to lock payment accounts"})
		return
	}
	for rows.Next() {
		var id string
		var balance int64
		if err := rows.Scan(&id, &balance); err != nil {
			rows.Close()
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read payment accounts"})
			return
		}
		balances[id] = balance
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read payment accounts"})
		return
	}
	senderBalance, senderFound := balances[senderID]
	receiverBalance, receiverFound := balances[receiverID]
	if !senderFound {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"payment account no longer exists"})
		return
	}
	if !receiverFound {
		writeJSON(w, http.StatusNotFound, errorResponse{"receiver not found"})
		return
	}
	if senderBalance < req.Amount {
		writeJSON(w, http.StatusConflict, errorResponse{"insufficient balance"})
		return
	}
	const maxInt64 = int64(1<<63 - 1)
	if req.Amount > maxInt64-receiverBalance {
		writeJSON(w, http.StatusConflict, errorResponse{"receiver balance would exceed the maximum"})
		return
	}

	if _, err := tx.Exec(ctx, `
		UPDATE users
		SET balance = balance - $1, updated_at = CURRENT_TIMESTAMP
		WHERE user_id::text = $2
	`, req.Amount, senderID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to deduct payment"})
		return
	}
	if _, err := tx.Exec(ctx, `
		UPDATE users
		SET balance = balance + $1, updated_at = CURRENT_TIMESTAMP
		WHERE user_id::text = $2
	`, req.Amount, receiverID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to credit receiver"})
		return
	}

	var payment Payment
	if err := tx.QueryRow(ctx, `
		INSERT INTO transactions (sender_id, receiver_id, amount, type, note, status, idempotency_key)
		VALUES ($1, $2, $3, 'DIRECT_PAYMENT', NULLIF($4, ''), 'SUCCESS', COALESCE(NULLIF($5, ''), gen_random_uuid()::text))
		RETURNING transaction_id::text, sender_id::text, receiver_id::text, amount, type,
		          COALESCE(note, ''), status, created_at
	`, senderID, receiverID, req.Amount, req.Note, req.IdempotencyKey).Scan(
		&payment.ID, &payment.SenderID, &payment.ReceiverID, &payment.Amount,
		&payment.Type, &payment.Note, &payment.Status, &payment.CreatedAt,
	); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to record payment"})
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to commit payment"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"payment":        payment,
		"sender_balance": senderBalance - req.Amount,
	})
}

func (h *PaymentHandler) history(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	rows, err := h.db.Query(r.Context(), `
		SELECT transaction_id::text, sender_id::text, receiver_id::text, amount, type,
		       COALESCE(note, ''), status, COALESCE(qr_id::text, ''), COALESCE(split_id::text, ''), created_at,
		       CASE WHEN sender_id::text = $1 THEN 'SENT' ELSE 'RECEIVED' END
		FROM transactions
		WHERE sender_id::text = $1 OR receiver_id::text = $1
		ORDER BY created_at DESC, transaction_id DESC
	`, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load payment history"})
		return
	}
	defer rows.Close()

	payments := make([]Payment, 0)
	for rows.Next() {
		var payment Payment
		if err := rows.Scan(
			&payment.ID, &payment.SenderID, &payment.ReceiverID, &payment.Amount,
			&payment.Type, &payment.Note, &payment.Status, &payment.QRID, &payment.SplitID, &payment.CreatedAt,
			&payment.Direction,
		); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read payment history"})
			return
		}
		payments = append(payments, payment)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read payment history"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"payments": payments})
}

func (h *PaymentHandler) lookupUser(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"query parameter q is required"})
		return
	}

	var userID, sakoeNumber, username string
	var isMerchant bool
	err := h.db.QueryRow(r.Context(), `
		SELECT user_id::text, COALESCE(sakoe_number, ''), username, is_merchant
		FROM users
		WHERE sakoe_number = $1 OR user_id::text = $1 OR LOWER(username) = LOWER($1)
		LIMIT 1
	`, q).Scan(&userID, &sakoeNumber, &username, &isMerchant)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errorResponse{"user not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to look up user"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":           userID,
		"sakoe_number": sakoeNumber,
		"username":     username,
		"is_merchant":  isMerchant,
	})
}
