package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type QRHandler struct {
	db *pgxpool.Pool
}

type CreateQRRequest struct {
	Type             string `json:"type"`
	Amount           *int64 `json:"amount"`
	ExpiresInSeconds *int64 `json:"expires_in_seconds"`
}

type PayQRRequest struct {
	Amount         int64  `json:"amount"`
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotency_key"`
}

type QRCode struct {
	QRID          string     `json:"qr_id"`
	Token         string     `json:"token"`
	OwnerID       string     `json:"owner_id"`
	OwnerUsername string     `json:"owner_username,omitempty"`
	Type          string     `json:"type"`
	Amount        *int64     `json:"amount,omitempty"`
	Status        string     `json:"status"`
	ExpiresAt     *time.Time `json:"expires_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
}

func generateQRToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func normalizeQRToken(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "sakoe:qr:")
	return strings.TrimSpace(trimmed)
}

func (h *QRHandler) create(w http.ResponseWriter, r *http.Request) {
	var req CreateQRRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	qrType := strings.ToUpper(strings.TrimSpace(req.Type))
	if qrType == "" {
		if req.Amount != nil && *req.Amount > 0 {
			qrType = "DYNAMIC"
		} else {
			qrType = "STATIC"
		}
	}
	if qrType != "STATIC" && qrType != "DYNAMIC" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"type must be STATIC or DYNAMIC"})
		return
	}

	var amountArg any
	if req.Amount != nil {
		if *req.Amount <= 0 {
			writeJSON(w, http.StatusBadRequest, errorResponse{"amount must be greater than zero"})
			return
		}
		amountArg = *req.Amount
	} else if qrType == "DYNAMIC" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"amount is required for DYNAMIC QR codes"})
		return
	}

	var expiresAtArg any
	if req.ExpiresInSeconds != nil {
		if *req.ExpiresInSeconds <= 0 {
			writeJSON(w, http.StatusBadRequest, errorResponse{"expires_in_seconds must be greater than zero"})
			return
		}
		t := time.Now().UTC().Add(time.Duration(*req.ExpiresInSeconds) * time.Second)
		expiresAtArg = t
	} else if qrType == "DYNAMIC" {
		t := time.Now().UTC().Add(15 * time.Minute)
		expiresAtArg = t
	}

	token, err := generateQRToken()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to generate QR token"})
		return
	}

	ownerID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	ctx := r.Context()

	var ownerUsername string
	if err := h.db.QueryRow(ctx, `SELECT username FROM users WHERE user_id::text = $1`, ownerID).Scan(&ownerUsername); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusUnauthorized, errorResponse{"account no longer exists"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to verify account"})
		return
	}

	var qr QRCode
	if err := h.db.QueryRow(ctx, `
		INSERT INTO qr_codes (token, owner_id, type, amount, status, expires_at)
		VALUES ($1, $2, $3, $4, 'ACTIVE', $5)
		RETURNING qr_id::text, token, owner_id::text, type, amount, status, expires_at, created_at
	`, token, ownerID, qrType, amountArg, expiresAtArg).Scan(
		&qr.QRID, &qr.Token, &qr.OwnerID, &qr.Type, &qr.Amount, &qr.Status, &qr.ExpiresAt, &qr.CreatedAt,
	); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to create QR code"})
		return
	}
	qr.OwnerUsername = ownerUsername

	writeJSON(w, http.StatusCreated, map[string]any{
		"qr":      qr,
		"payload": "sakoe:qr:" + qr.Token,
	})
}

func (h *QRHandler) listMine(w http.ResponseWriter, r *http.Request) {
	ownerID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	rows, err := h.db.Query(r.Context(), `
		SELECT q.qr_id::text, q.token, q.owner_id::text, u.username, q.type, q.amount,
		       CASE
		         WHEN q.status = 'ACTIVE' AND q.expires_at IS NOT NULL AND q.expires_at <= CURRENT_TIMESTAMP
		         THEN 'EXPIRED'
		         ELSE q.status
		       END,
		       q.expires_at, q.created_at
		FROM qr_codes q
		JOIN users u ON u.user_id = q.owner_id
		WHERE q.owner_id::text = $1
		ORDER BY q.created_at DESC
		LIMIT 50
	`, ownerID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load QR codes"})
		return
	}
	defer rows.Close()

	qrs := make([]QRCode, 0)
	for rows.Next() {
		var qr QRCode
		if err := rows.Scan(
			&qr.QRID, &qr.Token, &qr.OwnerID, &qr.OwnerUsername,
			&qr.Type, &qr.Amount, &qr.Status, &qr.ExpiresAt, &qr.CreatedAt,
		); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read QR codes"})
			return
		}
		qrs = append(qrs, qr)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read QR codes"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"qr_codes": qrs})
}

func (h *QRHandler) resolve(w http.ResponseWriter, r *http.Request) {
	token := normalizeQRToken(r.PathValue("token"))
	if token == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"QR token is required"})
		return
	}

	var qr QRCode
	err := h.db.QueryRow(r.Context(), `
		SELECT q.qr_id::text, q.token, q.owner_id::text, u.username, q.type, q.amount, q.status, q.expires_at, q.created_at
		FROM qr_codes q
		JOIN users u ON u.user_id = q.owner_id
		WHERE q.token = $1
	`, token).Scan(
		&qr.QRID, &qr.Token, &qr.OwnerID, &qr.OwnerUsername,
		&qr.Type, &qr.Amount, &qr.Status, &qr.ExpiresAt, &qr.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusNotFound, errorResponse{"QR code not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to resolve QR code"})
		return
	}

	if qr.Status == "ACTIVE" && qr.ExpiresAt != nil && !qr.ExpiresAt.After(time.Now().UTC()) {
		qr.Status = "EXPIRED"
	}
	if qr.Status != "ACTIVE" {
		writeJSON(w, http.StatusConflict, errorResponse{"QR code is " + strings.ToLower(qr.Status)})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"qr": qr})
}

func (h *QRHandler) pay(w http.ResponseWriter, r *http.Request) {
	token := normalizeQRToken(r.PathValue("token"))
	if token == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"QR token is required"})
		return
	}

	var req PayQRRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)

	senderID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	ctx := r.Context()

	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to start QR payment"})
		return
	}
	defer tx.Rollback(ctx)

	if req.IdempotencyKey != "" {
		var existing Payment
		err := tx.QueryRow(ctx, `
			SELECT transaction_id::text, sender_id::text, receiver_id::text, amount, type,
			       COALESCE(note, ''), status, COALESCE(qr_id::text, ''), created_at
			FROM transactions
			WHERE idempotency_key = $1 AND sender_id::text = $2
		`, req.IdempotencyKey, senderID).Scan(
			&existing.ID, &existing.SenderID, &existing.ReceiverID, &existing.Amount,
			&existing.Type, &existing.Note, &existing.Status, &existing.QRID, &existing.CreatedAt,
		)
		if err == nil {
			var senderBalance int64
			_ = tx.QueryRow(ctx, `SELECT balance FROM users WHERE user_id::text = $1`, senderID).Scan(&senderBalance)
			writeJSON(w, http.StatusOK, map[string]any{
				"payment":        existing,
				"sender_balance": senderBalance,
			})
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to verify idempotency key"})
			return
		}
	}

	var qr QRCode
	if err := tx.QueryRow(ctx, `
		SELECT qr_id::text, token, owner_id::text, type, amount, status, expires_at, created_at
		FROM qr_codes
		WHERE token = $1
		FOR UPDATE
	`, token).Scan(
		&qr.QRID, &qr.Token, &qr.OwnerID, &qr.Type, &qr.Amount, &qr.Status, &qr.ExpiresAt, &qr.CreatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, errorResponse{"QR code not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to lock QR code"})
		return
	}

	if qr.Status == "ACTIVE" && qr.ExpiresAt != nil && !qr.ExpiresAt.After(time.Now().UTC()) {
		_, _ = tx.Exec(ctx, `UPDATE qr_codes SET status = 'EXPIRED' WHERE qr_id = $1`, qr.QRID)
		_ = tx.Commit(ctx)
		writeJSON(w, http.StatusConflict, errorResponse{"QR code has expired"})
		return
	}
	if qr.Status != "ACTIVE" {
		writeJSON(w, http.StatusConflict, errorResponse{"QR code is " + strings.ToLower(qr.Status)})
		return
	}
	if qr.OwnerID == senderID {
		writeJSON(w, http.StatusBadRequest, errorResponse{"cannot pay your own QR code"})
		return
	}

	payAmount := req.Amount
	if qr.Type == "DYNAMIC" && qr.Amount != nil {
		if payAmount > 0 && payAmount != *qr.Amount {
			writeJSON(w, http.StatusBadRequest, errorResponse{"amount does not match dynamic QR amount"})
			return
		}
		payAmount = *qr.Amount
	}
	if payAmount <= 0 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"amount must be greater than zero"})
		return
	}

	balances := make(map[string]int64, 2)
	rows, err := tx.Query(ctx, `
		SELECT user_id::text, balance
		FROM users
		WHERE user_id::text = $1 OR user_id::text = $2
		ORDER BY user_id
		FOR UPDATE
	`, senderID, qr.OwnerID)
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
	receiverBalance, receiverFound := balances[qr.OwnerID]
	if !senderFound {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"payment account no longer exists"})
		return
	}
	if !receiverFound {
		writeJSON(w, http.StatusNotFound, errorResponse{"QR owner account not found"})
		return
	}
	if senderBalance < payAmount {
		writeJSON(w, http.StatusConflict, errorResponse{"insufficient balance"})
		return
	}
	const maxInt64 = int64(1<<63 - 1)
	if payAmount > maxInt64-receiverBalance {
		writeJSON(w, http.StatusConflict, errorResponse{"receiver balance would exceed the maximum"})
		return
	}

	if _, err := tx.Exec(ctx, `
		UPDATE users
		SET balance = balance - $1, updated_at = CURRENT_TIMESTAMP
		WHERE user_id::text = $2
	`, payAmount, senderID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to deduct payment"})
		return
	}
	if _, err := tx.Exec(ctx, `
		UPDATE users
		SET balance = balance + $1, updated_at = CURRENT_TIMESTAMP
		WHERE user_id::text = $2
	`, payAmount, qr.OwnerID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to credit receiver"})
		return
	}

	if qr.Type == "DYNAMIC" {
		if _, err := tx.Exec(ctx, `UPDATE qr_codes SET status = 'USED' WHERE qr_id = $1`, qr.QRID); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update QR status"})
			return
		}
	}

	var payment Payment
	if err := tx.QueryRow(ctx, `
		INSERT INTO transactions (sender_id, receiver_id, amount, type, note, status, qr_id, idempotency_key)
		VALUES ($1, $2, $3, 'QR_PAYMENT', NULLIF($4, ''), 'SUCCESS', $5, COALESCE(NULLIF($6, ''), gen_random_uuid()::text))
		RETURNING transaction_id::text, sender_id::text, receiver_id::text, amount, type,
		          COALESCE(note, ''), status, COALESCE(qr_id::text, ''), created_at
	`, senderID, qr.OwnerID, payAmount, req.Note, qr.QRID, req.IdempotencyKey).Scan(
		&payment.ID, &payment.SenderID, &payment.ReceiverID, &payment.Amount,
		&payment.Type, &payment.Note, &payment.Status, &payment.QRID, &payment.CreatedAt,
	); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to record QR payment"})
		return
	}

	if err := tx.Commit(ctx); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to commit QR payment"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"payment":        payment,
		"qr_id":          qr.QRID,
		"sender_balance": senderBalance - payAmount,
	})
}
