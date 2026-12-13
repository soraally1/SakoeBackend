package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type SplitBillHandler struct {
	db *pgxpool.Pool
}

type SplitParticipantInput struct {
	UserID   string `json:"user_id"`
	Username string `json:"username"`
	Email    string `json:"email"`
	Amount   int64  `json:"amount"`
}

type CreateSplitBillRequest struct {
	ReceiverID       string                  `json:"receiver_id"`
	ReceiverUsername string                  `json:"receiver_username"`
	Email            string                  `json:"email"`
	TotalAmount      int64                   `json:"total_amount"`
	Participants     []SplitParticipantInput `json:"participants"`
	ConfirmNow       bool                    `json:"confirm_now"`
	Note             string                  `json:"note"`
}

type RespondSplitRequest struct {
	InviteStatus string `json:"invite_status"`
	Amount       *int64 `json:"amount,omitempty"`
}

type PaySplitShareRequest struct {
	Note           string `json:"note"`
	IdempotencyKey string `json:"idempotency_key"`
}

type SplitParticipant struct {
	ParticipantID string    `json:"participant_id"`
	SplitID       string    `json:"split_id"`
	UserID        string    `json:"user_id"`
	Username      string    `json:"username,omitempty"`
	InviteStatus  string    `json:"invite_status"`
	Amount        int64     `json:"amount"`
	PayStatus     string    `json:"pay_status"`
	TransactionID string    `json:"transaction_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

type SplitBill struct {
	SplitID      string             `json:"split_id"`
	HostID       string             `json:"host_id"`
	ReceiverID   string             `json:"receiver_id"`
	TotalAmount  int64              `json:"total_amount"`
	Status       string             `json:"status"`
	ConfirmedAt  *time.Time         `json:"confirmed_at,omitempty"`
	CreatedAt    time.Time          `json:"created_at"`
	UpdatedAt    time.Time          `json:"updated_at"`
	Participants []SplitParticipant `json:"participants,omitempty"`
}

func lookupUserInTx(ctx context.Context, tx pgx.Tx, userID, username, email string) (string, string, int, string) {
	userID = strings.ToLower(strings.TrimSpace(userID))
	username = strings.TrimSpace(username)
	email = strings.ToLower(strings.TrimSpace(email))

	count := 0
	for _, s := range []string{userID, username, email} {
		if s != "" {
			count++
		}
	}
	if count != 1 {
		return "", "", http.StatusBadRequest, "provide exactly one of id, username, or email"
	}

	whereClause := "(user_id::text = $1 OR sakoe_number = $1)"
	val := userID
	if username != "" {
		whereClause = "username = $1"
		val = username
	} else if email != "" {
		whereClause = "email = $1"
		val = email
	}

	var id, uname string
	if err := tx.QueryRow(ctx, `SELECT user_id::text, username FROM users WHERE `+whereClause, val).Scan(&id, &uname); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", http.StatusNotFound, "user not found"
		}
		return "", "", http.StatusInternalServerError, "failed to look up user"
	}
	return id, uname, 0, ""
}

func (h *SplitBillHandler) create(w http.ResponseWriter, r *http.Request) {
	var req CreateSplitBillRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if len(req.Participants) == 0 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"at least one participant is required"})
		return
	}
	req.Note = strings.TrimSpace(req.Note)

	hostID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	ctx := r.Context()

	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to start split bill"})
		return
	}
	defer tx.Rollback(ctx)

	receiverID, _, code, msg := lookupUserInTx(ctx, tx, req.ReceiverID, req.ReceiverUsername, req.Email)
	if code != 0 {
		writeJSON(w, code, errorResponse{"receiver: " + msg})
		return
	}

	type resolvedParticipant struct {
		userID   string
		username string
		amount   int64
	}
	seen := make(map[string]bool, len(req.Participants))
	resolved := make([]resolvedParticipant, 0, len(req.Participants))
	var totalAmount int64
	const maxInt64 = int64(1<<63 - 1)

	for _, p := range req.Participants {
		if req.ConfirmNow && p.Amount <= 0 {
			writeJSON(w, http.StatusBadRequest, errorResponse{"participant amount must be greater than zero"})
			return
		}
		if p.Amount < 0 {
			writeJSON(w, http.StatusBadRequest, errorResponse{"participant amount cannot be negative"})
			return
		}
		uid, uname, pCode, pMsg := lookupUserInTx(ctx, tx, p.UserID, p.Username, p.Email)
		if pCode != 0 {
			writeJSON(w, pCode, errorResponse{"participant: " + pMsg})
			return
		}
		if uid == receiverID {
			writeJSON(w, http.StatusBadRequest, errorResponse{"participant cannot be the receiver"})
			return
		}
		if seen[uid] {
			writeJSON(w, http.StatusBadRequest, errorResponse{"duplicate participant in split bill"})
			return
		}
		if p.Amount > maxInt64-totalAmount {
			writeJSON(w, http.StatusBadRequest, errorResponse{"total split bill amount overflow"})
			return
		}
		seen[uid] = true
		totalAmount += p.Amount
		resolved = append(resolved, resolvedParticipant{
			userID:   uid,
			username: uname,
			amount:   p.Amount,
		})
	}
	if req.TotalAmount > 0 {
		totalAmount = req.TotalAmount
	}
	if totalAmount <= 0 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"total_amount must be greater than zero"})
		return
	}

	initialStatus := "PENDING"
	var confirmedAtArg any
	if req.ConfirmNow {
		initialStatus = "COMPLETED"
		now := time.Now().UTC()
		confirmedAtArg = now
	}

	var sb SplitBill
	if err := tx.QueryRow(ctx, `
		INSERT INTO split_bills (host_id, receiver_id, total_amount, status, confirmed_at)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING split_id::text, host_id::text, receiver_id::text, total_amount, status, confirmed_at, created_at, updated_at
	`, hostID, receiverID, totalAmount, initialStatus, confirmedAtArg).Scan(
		&sb.SplitID, &sb.HostID, &sb.ReceiverID, &sb.TotalAmount,
		&sb.Status, &sb.ConfirmedAt, &sb.CreatedAt, &sb.UpdatedAt,
	); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to create split bill"})
		return
	}

	var hostBalance int64
	if req.ConfirmNow {
		// Lock receiver + all participant accounts in deterministic ID order to avoid deadlocks.
		lockIDs := make([]string, 0, len(resolved)+1)
		lockIDs = append(lockIDs, receiverID)
		for _, rp := range resolved {
			lockIDs = append(lockIDs, rp.userID)
		}

		balances := make(map[string]int64, len(lockIDs))
		rows, err := tx.Query(ctx, `
			SELECT user_id::text, balance
			FROM users
			WHERE user_id::text = ANY($1)
			ORDER BY user_id
			FOR UPDATE
		`, lockIDs)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to lock split bill accounts"})
			return
		}
		for rows.Next() {
			var id string
			var bal int64
			if err := rows.Scan(&id, &bal); err != nil {
				rows.Close()
				writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read account balances"})
				return
			}
			balances[id] = bal
		}
		rowsErr := rows.Err()
		rows.Close()
		if rowsErr != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read account balances"})
			return
		}

		receiverBalance, receiverOK := balances[receiverID]
		if !receiverOK {
			writeJSON(w, http.StatusNotFound, errorResponse{"receiver not found"})
			return
		}
		if totalAmount > maxInt64-receiverBalance {
			writeJSON(w, http.StatusConflict, errorResponse{"receiver balance would exceed the maximum"})
			return
		}

		for _, rp := range resolved {
			bal, ok := balances[rp.userID]
			if !ok {
				writeJSON(w, http.StatusNotFound, errorResponse{"participant account not found"})
				return
			}
			if bal < rp.amount {
				writeJSON(w, http.StatusConflict, errorResponse{"insufficient balance for participant " + rp.username})
				return
			}
		}

		for _, rp := range resolved {
			if _, err := tx.Exec(ctx, `
				UPDATE users
				SET balance = balance - $1, updated_at = CURRENT_TIMESTAMP
				WHERE user_id::text = $2
			`, rp.amount, rp.userID); err != nil {
				writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to deduct participant balance"})
				return
			}

			var txID string
			if err := tx.QueryRow(ctx, `
				INSERT INTO transactions (sender_id, receiver_id, amount, type, note, status, split_id, idempotency_key)
				VALUES ($1, $2, $3, 'SPLIT_BILL', NULLIF($4, ''), 'SUCCESS', $5, gen_random_uuid()::text)
				RETURNING transaction_id::text
			`, rp.userID, receiverID, rp.amount, req.Note, sb.SplitID).Scan(&txID); err != nil {
				writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to record split bill transaction"})
				return
			}

			var sp SplitParticipant
			if err := tx.QueryRow(ctx, `
				INSERT INTO split_participants (split_id, user_id, invite_status, amount, pay_status, transaction_id)
				VALUES ($1, $2, 'ACCEPTED', $3, 'PAID', $4)
				RETURNING participant_id::text, split_id::text, user_id::text, invite_status, amount, pay_status, COALESCE(transaction_id::text, ''), created_at, updated_at
			`, sb.SplitID, rp.userID, rp.amount, txID).Scan(
				&sp.ParticipantID, &sp.SplitID, &sp.UserID, &sp.InviteStatus,
				&sp.Amount, &sp.PayStatus, &sp.TransactionID, &sp.CreatedAt, &sp.UpdatedAt,
			); err != nil {
				writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to save split participant"})
				return
			}
			sp.Username = rp.username
			sb.Participants = append(sb.Participants, sp)
		}

		if _, err := tx.Exec(ctx, `
			UPDATE users
			SET balance = balance + $1, updated_at = CURRENT_TIMESTAMP
			WHERE user_id::text = $2
		`, totalAmount, receiverID); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to credit receiver"})
			return
		}

		_ = tx.QueryRow(ctx, `SELECT balance FROM users WHERE user_id::text = $1`, hostID).Scan(&hostBalance)
	} else {
		for _, rp := range resolved {
			inviteStatus := "PENDING"
			if rp.userID == hostID {
				inviteStatus = "ACCEPTED"
			}
			var sp SplitParticipant
			if err := tx.QueryRow(ctx, `
				INSERT INTO split_participants (split_id, user_id, invite_status, amount, pay_status)
				VALUES ($1, $2, $3, $4, 'UNPAID')
				RETURNING participant_id::text, split_id::text, user_id::text, invite_status, amount, pay_status, COALESCE(transaction_id::text, ''), created_at, updated_at
			`, sb.SplitID, rp.userID, inviteStatus, rp.amount).Scan(
				&sp.ParticipantID, &sp.SplitID, &sp.UserID, &sp.InviteStatus,
				&sp.Amount, &sp.PayStatus, &sp.TransactionID, &sp.CreatedAt, &sp.UpdatedAt,
			); err != nil {
				writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to save split participant"})
				return
			}
			sp.Username = rp.username
			sb.Participants = append(sb.Participants, sp)
		}
		_ = tx.QueryRow(ctx, `SELECT balance FROM users WHERE user_id::text = $1`, hostID).Scan(&hostBalance)
	}

	if err := tx.Commit(ctx); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to commit split bill"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"split_bill":   sb,
		"host_balance": hostBalance,
	})
}

func (h *SplitBillHandler) list(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	rows, err := h.db.Query(r.Context(), `
		SELECT DISTINCT sb.split_id::text, sb.host_id::text, sb.receiver_id::text,
		       sb.total_amount, sb.status, sb.confirmed_at, sb.created_at, sb.updated_at
		FROM split_bills sb
		LEFT JOIN split_participants sp ON sp.split_id = sb.split_id
		WHERE sb.host_id::text = $1 OR sp.user_id::text = $1
		ORDER BY sb.created_at DESC
		LIMIT 50
	`, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load split bills"})
		return
	}
	defer rows.Close()

	bills := make([]SplitBill, 0)
	for rows.Next() {
		var sb SplitBill
		if err := rows.Scan(
			&sb.SplitID, &sb.HostID, &sb.ReceiverID, &sb.TotalAmount,
			&sb.Status, &sb.ConfirmedAt, &sb.CreatedAt, &sb.UpdatedAt,
		); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read split bills"})
			return
		}
		bills = append(bills, sb)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read split bills"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"split_bills": bills})
}

func (h *SplitBillHandler) listInvites(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	rows, err := h.db.Query(r.Context(), `
		SELECT sp.participant_id::text, sb.split_id::text, sb.host_id::text, hu.username,
		       sb.receiver_id::text, ru.username, sp.amount, sb.total_amount,
		       sp.invite_status, sp.pay_status, sb.created_at
		FROM split_participants sp
		JOIN split_bills sb ON sb.split_id = sp.split_id
		JOIN users hu ON hu.user_id = sb.host_id
		JOIN users ru ON ru.user_id = sb.receiver_id
		WHERE sp.user_id::text = $1
		  AND sp.pay_status = 'UNPAID'
		  AND sp.invite_status IN ('PENDING', 'ACCEPTED')
		  AND sb.status NOT IN ('CANCELLED', 'COMPLETED')
		ORDER BY sb.created_at DESC
		LIMIT 20
	`, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load split bill invites"})
		return
	}
	defer rows.Close()

	invites := make([]map[string]any, 0)
	for rows.Next() {
		var participantID, splitID, hostID, hostUsername, receiverID, receiverUsername, inviteStatus, payStatus string
		var amount, totalAmount int64
		var createdAt time.Time
		if err := rows.Scan(
			&participantID, &splitID, &hostID, &hostUsername,
			&receiverID, &receiverUsername, &amount, &totalAmount,
			&inviteStatus, &payStatus, &createdAt,
		); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read split bill invites"})
			return
		}
		invites = append(invites, map[string]any{
			"participant_id":    participantID,
			"split_id":          splitID,
			"host_id":           hostID,
			"host_username":     hostUsername,
			"receiver_id":       receiverID,
			"receiver_username": receiverUsername,
			"amount":            amount,
			"total_amount":      totalAmount,
			"invite_status":     inviteStatus,
			"pay_status":        payStatus,
			"created_at":        createdAt,
		})
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read split bill invites"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"invites": invites})
}

func (h *SplitBillHandler) getByID(w http.ResponseWriter, r *http.Request) {
	splitID := strings.TrimSpace(r.PathValue("id"))
	userID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	ctx := r.Context()

	var sb SplitBill
	if err := h.db.QueryRow(ctx, `
		SELECT split_id::text, host_id::text, receiver_id::text, total_amount,
		       status, confirmed_at, created_at, updated_at
		FROM split_bills
		WHERE split_id::text = $1
	`, splitID).Scan(
		&sb.SplitID, &sb.HostID, &sb.ReceiverID, &sb.TotalAmount,
		&sb.Status, &sb.ConfirmedAt, &sb.CreatedAt, &sb.UpdatedAt,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, errorResponse{"split bill not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load split bill"})
		return
	}

	rows, err := h.db.Query(ctx, `
		SELECT sp.participant_id::text, sp.split_id::text, sp.user_id::text, u.username,
		       sp.invite_status, sp.amount, sp.pay_status, COALESCE(sp.transaction_id::text, ''),
		       sp.created_at, sp.updated_at
		FROM split_participants sp
		JOIN users u ON u.user_id = sp.user_id
		WHERE sp.split_id::text = $1
		ORDER BY sp.created_at ASC
	`, splitID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load participants"})
		return
	}
	defer rows.Close()

	allowed := sb.HostID == userID || sb.ReceiverID == userID
	sb.Participants = make([]SplitParticipant, 0)
	for rows.Next() {
		var sp SplitParticipant
		if err := rows.Scan(
			&sp.ParticipantID, &sp.SplitID, &sp.UserID, &sp.Username,
			&sp.InviteStatus, &sp.Amount, &sp.PayStatus, &sp.TransactionID,
			&sp.CreatedAt, &sp.UpdatedAt,
		); err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read participants"})
			return
		}
		if sp.UserID == userID {
			allowed = true
		}
		sb.Participants = append(sb.Participants, sp)
	}
	if err := rows.Err(); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read participants"})
		return
	}
	if !allowed {
		writeJSON(w, http.StatusForbidden, errorResponse{"access denied"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"split_bill": sb})
}

func (h *SplitBillHandler) respond(w http.ResponseWriter, r *http.Request) {
	splitID := strings.TrimSpace(r.PathValue("id"))
	userID, _ := r.Context().Value(paymentUserIDKey{}).(string)

	var req RespondSplitRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	status := strings.ToUpper(strings.TrimSpace(req.InviteStatus))
	if status != "ACCEPTED" && status != "DECLINED" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"invite_status must be ACCEPTED or DECLINED"})
		return
	}

	if req.Amount != nil {
		if *req.Amount <= 0 {
			writeJSON(w, http.StatusBadRequest, errorResponse{"amount must be greater than zero"})
			return
		}
		var totalAmount int64
		if err := h.db.QueryRow(r.Context(), `SELECT total_amount FROM split_bills WHERE split_id::text = $1`, splitID).Scan(&totalAmount); err != nil {
			writeJSON(w, http.StatusNotFound, errorResponse{"split bill not found"})
			return
		}
		if *req.Amount > totalAmount {
			writeJSON(w, http.StatusBadRequest, errorResponse{"amount cannot exceed total_amount"})
			return
		}
		result, err := h.db.Exec(r.Context(), `
			UPDATE split_participants
			SET invite_status = $1, amount = $2, updated_at = CURRENT_TIMESTAMP
			WHERE split_id::text = $3 AND user_id::text = $4 AND pay_status = 'UNPAID'
		`, status, *req.Amount, splitID, userID)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update invite status"})
			return
		}
		if result.RowsAffected() == 0 {
			writeJSON(w, http.StatusNotFound, errorResponse{"pending split participant not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"split_id":      splitID,
			"invite_status": status,
			"amount":        *req.Amount,
		})
		return
	}

	result, err := h.db.Exec(r.Context(), `
		UPDATE split_participants
		SET invite_status = $1, updated_at = CURRENT_TIMESTAMP
		WHERE split_id::text = $2 AND user_id::text = $3 AND pay_status = 'UNPAID'
	`, status, splitID, userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update invite status"})
		return
	}
	if result.RowsAffected() == 0 {
		writeJSON(w, http.StatusNotFound, errorResponse{"pending split participant not found"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"split_id":      splitID,
		"invite_status": status,
	})
}

func (h *SplitBillHandler) payShare(w http.ResponseWriter, r *http.Request) {
	splitID := strings.TrimSpace(r.PathValue("id"))
	senderID, _ := r.Context().Value(paymentUserIDKey{}).(string)

	var req PaySplitShareRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	req.Note = strings.TrimSpace(req.Note)
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)

	ctx := r.Context()
	tx, err := h.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to start split payment"})
		return
	}
	defer tx.Rollback(ctx)

	var receiverID, sbStatus string
	if err := tx.QueryRow(ctx, `
		SELECT receiver_id::text, status
		FROM split_bills
		WHERE split_id::text = $1
		FOR UPDATE
	`, splitID).Scan(&receiverID, &sbStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, errorResponse{"split bill not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to lock split bill"})
		return
	}
	if sbStatus == "CANCELLED" || sbStatus == "COMPLETED" {
		writeJSON(w, http.StatusConflict, errorResponse{"split bill is already " + strings.ToLower(sbStatus)})
		return
	}

	var participantID, payStatus string
	var shareAmount int64
	if err := tx.QueryRow(ctx, `
		SELECT participant_id::text, amount, pay_status
		FROM split_participants
		WHERE split_id::text = $1 AND user_id::text = $2
		FOR UPDATE
	`, splitID, senderID).Scan(&participantID, &shareAmount, &payStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, errorResponse{"you are not a participant in this split bill"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to lock participant"})
		return
	}
	if payStatus == "PAID" {
		writeJSON(w, http.StatusConflict, errorResponse{"your share is already paid"})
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
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to lock accounts"})
		return
	}
	for rows.Next() {
		var id string
		var bal int64
		if err := rows.Scan(&id, &bal); err != nil {
			rows.Close()
			writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read accounts"})
			return
		}
		balances[id] = bal
	}
	rowsErr := rows.Err()
	rows.Close()
	if rowsErr != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to read accounts"})
		return
	}

	senderBalance, senderOK := balances[senderID]
	receiverBalance, receiverOK := balances[receiverID]
	if !senderOK {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"account no longer exists"})
		return
	}
	if !receiverOK {
		writeJSON(w, http.StatusNotFound, errorResponse{"receiver not found"})
		return
	}
	if senderBalance < shareAmount {
		writeJSON(w, http.StatusConflict, errorResponse{"insufficient balance"})
		return
	}
	const maxInt64 = int64(1<<63 - 1)
	if shareAmount > maxInt64-receiverBalance {
		writeJSON(w, http.StatusConflict, errorResponse{"receiver balance would exceed the maximum"})
		return
	}

	if _, err := tx.Exec(ctx, `
		UPDATE users SET balance = balance - $1, updated_at = CURRENT_TIMESTAMP WHERE user_id::text = $2
	`, shareAmount, senderID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to deduct balance"})
		return
	}
	if _, err := tx.Exec(ctx, `
		UPDATE users SET balance = balance + $1, updated_at = CURRENT_TIMESTAMP WHERE user_id::text = $2
	`, shareAmount, receiverID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to credit receiver"})
		return
	}

	var payment Payment
	if err := tx.QueryRow(ctx, `
		INSERT INTO transactions (sender_id, receiver_id, amount, type, note, status, split_id, idempotency_key)
		VALUES ($1, $2, $3, 'SPLIT_BILL', NULLIF($4, ''), 'SUCCESS', $5, COALESCE(NULLIF($6, ''), gen_random_uuid()::text))
		RETURNING transaction_id::text, sender_id::text, receiver_id::text, amount, type,
		          COALESCE(note, ''), status, COALESCE(split_id::text, ''), created_at
	`, senderID, receiverID, shareAmount, req.Note, splitID, req.IdempotencyKey).Scan(
		&payment.ID, &payment.SenderID, &payment.ReceiverID, &payment.Amount,
		&payment.Type, &payment.Note, &payment.Status, &payment.SplitID, &payment.CreatedAt,
	); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to record split payment"})
		return
	}

	if _, err := tx.Exec(ctx, `
		UPDATE split_participants
		SET invite_status = 'ACCEPTED', pay_status = 'PAID', transaction_id = $1, updated_at = CURRENT_TIMESTAMP
		WHERE participant_id::text = $2
	`, payment.ID, participantID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update participant status"})
		return
	}

	var unpaidCount int64
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FROM split_participants WHERE split_id::text = $1 AND pay_status <> 'PAID'
	`, splitID).Scan(&unpaidCount); err == nil && unpaidCount == 0 {
		_, _ = tx.Exec(ctx, `
			UPDATE split_bills
			SET status = 'COMPLETED', confirmed_at = COALESCE(confirmed_at, CURRENT_TIMESTAMP), updated_at = CURRENT_TIMESTAMP
			WHERE split_id::text = $1
		`, splitID)
	}

	if err := tx.Commit(ctx); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to commit split payment"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"payment":        payment,
		"sender_balance": senderBalance - shareAmount,
	})
}
