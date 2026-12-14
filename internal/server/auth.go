package server

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/smtp"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

type AuthHandler struct {
	db        *pgxpool.Pool
	jwtSecret []byte
}

type RegisterRequest struct {
	Username   string `json:"username"`
	Email      string `json:"email"`
	Password   string `json:"password"`
	Role       string `json:"role"`
	IsMerchant bool   `json:"is_merchant"`
}

type LoginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type AuthUser struct {
	ID          string `json:"id"`
	SakoeNumber string `json:"sakoe_number"`
	Username    string `json:"username"`
	Email       string `json:"email"`
	Role        string `json:"role"`
	IsMerchant  bool   `json:"is_merchant"`
	Balance     int64  `json:"balance"`
}

type AuthResponse struct {
	Token string   `json:"token"`
	User  AuthUser `json:"user"`
}

type errorResponse struct {
	Error string `json:"error"`
}

func (h *AuthHandler) register(w http.ResponseWriter, r *http.Request) {
	var req RegisterRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if req.Username == "" || req.Email == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"username, email, and password are required"})
		return
	}
	if len(req.Password) < 8 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"password must be at least 8 characters"})
		return
	}

	req.Role = strings.ToUpper(strings.TrimSpace(req.Role))
	if req.Role == "" {
		req.Role = "MERCHANT"
		if !req.IsMerchant {
			req.Role = "USER"
		}
	}
	if req.IsMerchant && req.Role == "USER" {
		req.Role = "MERCHANT"
	}
	if req.Role != "USER" && req.Role != "MERCHANT" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"role must be USER or MERCHANT"})
		return
	}

	passwordHash, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to secure password"})
		return
	}

	var user AuthUser
	err = h.db.QueryRow(r.Context(), `
		INSERT INTO users (username, email, password_hash, role, is_merchant, balance, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 0, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)
		RETURNING user_id::text, COALESCE(sakoe_number, ''), username, email, role, is_merchant, balance
	`, req.Username, req.Email, string(passwordHash), req.Role, req.IsMerchant).Scan(
		&user.ID, &user.SakoeNumber, &user.Username, &user.Email, &user.Role, &user.IsMerchant, &user.Balance,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			writeJSON(w, http.StatusConflict, errorResponse{"username or email already exists"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to create account"})
		return
	}

	token, err := h.createToken(user)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to create token"})
		return
	}

	writeJSON(w, http.StatusCreated, AuthResponse{Token: token, User: user})
}

func (h *AuthHandler) login(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}

	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if req.Email == "" || req.Password == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"email and password are required"})
		return
	}

	var user AuthUser
	var passwordHash string
	err := h.db.QueryRow(r.Context(), `
		SELECT user_id::text, COALESCE(sakoe_number, ''), username, email, password_hash, role, is_merchant, balance
		FROM users
		WHERE email = $1
	`, req.Email).Scan(
		&user.ID,
		&user.SakoeNumber,
		&user.Username,
		&user.Email,
		&passwordHash,
		&user.Role,
		&user.IsMerchant,
		&user.Balance,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"invalid email or password"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to authenticate"})
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(req.Password)); err != nil {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"invalid email or password"})
		return
	}

	_, _ = h.db.Exec(r.Context(), `
		UPDATE users
		SET last_access_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
		WHERE user_id = $1
	`, user.ID)

	token, err := h.createToken(user)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to create token"})
		return
	}

	writeJSON(w, http.StatusOK, AuthResponse{Token: token, User: user})
}

func (h *AuthHandler) me(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	var user AuthUser
	err := h.db.QueryRow(r.Context(), `
		SELECT user_id::text, COALESCE(sakoe_number, ''), username, email, role, is_merchant, balance
		FROM users
		WHERE user_id::text = $1
	`, userID).Scan(
		&user.ID,
		&user.SakoeNumber,
		&user.Username,
		&user.Email,
		&user.Role,
		&user.IsMerchant,
		&user.Balance,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"account no longer exists"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to load profile"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": user})
}

type ChangePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

func (h *AuthHandler) changePassword(w http.ResponseWriter, r *http.Request) {
	var req ChangePasswordRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	if req.CurrentPassword == "" || req.NewPassword == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"current_password and new_password are required"})
		return
	}
	if len(req.NewPassword) < 8 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"password must be at least 8 characters"})
		return
	}

	userID, _ := r.Context().Value(paymentUserIDKey{}).(string)
	var existingHash string
	if err := h.db.QueryRow(r.Context(), `SELECT password_hash FROM users WHERE user_id::text = $1`, userID).Scan(&existingHash); err != nil {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"account no longer exists"})
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(existingHash), []byte(req.CurrentPassword)); err != nil {
		writeJSON(w, http.StatusUnauthorized, errorResponse{"current password is incorrect"})
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to secure password"})
		return
	}
	if _, err := h.db.Exec(r.Context(), `
		UPDATE users SET password_hash = $1, updated_at = CURRENT_TIMESTAMP WHERE user_id::text = $2
	`, string(newHash), userID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update password"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "password_updated"})
}

func generateSixDigitOTP() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

type ResetPasswordRequestInput struct {
	Email string `json:"email"`
}

type ResetPasswordVerifyInput struct {
	Email string `json:"email"`
	OTP   string `json:"otp"`
}

type ResetPasswordConfirmInput struct {
	Email       string `json:"email"`
	OTP         string `json:"otp"`
	NewPassword string `json:"new_password"`
}

func sendOTPEmail(toEmail, otp string) (bool, error) {
	host := strings.TrimSpace(os.Getenv("SMTP_HOST"))
	user := strings.TrimSpace(os.Getenv("SMTP_USER"))
	pass := strings.TrimSpace(os.Getenv("SMTP_PASS"))
	if host == "" || user == "" || pass == "" {
		return false, nil
	}
	port := strings.TrimSpace(os.Getenv("SMTP_PORT"))
	if port == "" {
		port = "587"
	}
	from := strings.TrimSpace(os.Getenv("SMTP_FROM"))
	if from == "" {
		from = user
	}

	subject := "Kode OTP Reset Password Sakoe"
	body := fmt.Sprintf(
		"Halo,\r\n\r\nKode OTP untuk reset password akun Sakoe kamu adalah:\r\n\r\n%s\r\n\r\nKode ini berlaku selama 5 menit. Jangan bagikan kode ini kepada siapa pun.\r\n\r\nSalam,\r\nTim Sakoe",
		otp,
	)
	msg := []byte(
		"From: " + from + "\r\n" +
			"To: " + toEmail + "\r\n" +
			"Subject: " + subject + "\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: text/plain; charset=\"UTF-8\"\r\n\r\n" +
			body + "\r\n",
	)

	auth := smtp.PlainAuth("", user, pass, host)
	if err := smtp.SendMail(host+":"+port, auth, from, []string{toEmail}, msg); err != nil {
		return true, err
	}
	return true, nil
}

func (h *AuthHandler) requestPasswordReset(w http.ResponseWriter, r *http.Request) {
	var req ResetPasswordRequestInput
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"email is required"})
		return
	}

	var userID string
	if err := h.db.QueryRow(r.Context(), `SELECT user_id::text FROM users WHERE email = $1`, email).Scan(&userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, errorResponse{"email tidak terdaftar pada akun manapun"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to look up email"})
		return
	}

	otp, err := generateSixDigitOTP()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to generate OTP"})
		return
	}

	expiresAt := time.Now().UTC().Add(5 * time.Minute)
	if _, err := h.db.Exec(r.Context(), `
		INSERT INTO password_reset_otps (user_id, email, otp_code, expires_at, used)
		VALUES ($1, $2, $3, $4, FALSE)
	`, userID, email, otp, expiresAt); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to save OTP"})
		return
	}

	emailConfigured, mailErr := sendOTPEmail(email, otp)
	if mailErr != nil {
		log.Printf("Failed to send OTP email to %s: %v", email, mailErr)
		writeJSON(w, http.StatusInternalServerError, errorResponse{"gagal mengirim email OTP, periksa konfigurasi SMTP"})
		return
	}

	resp := map[string]any{
		"status":             "otp_sent",
		"expires_in_seconds": 300,
		"email_sent":         emailConfigured,
	}
	if !emailConfigured {
		resp["otp_preview"] = otp
	}

	writeJSON(w, http.StatusOK, resp)
}

func (h *AuthHandler) verifyPasswordResetOTP(w http.ResponseWriter, r *http.Request) {
	var req ResetPasswordVerifyInput
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	otp := strings.TrimSpace(req.OTP)
	if email == "" || otp == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"email and otp are required"})
		return
	}

	var otpID string
	err := h.db.QueryRow(r.Context(), `
		SELECT id::text
		FROM password_reset_otps
		WHERE email = $1 AND otp_code = $2 AND used = FALSE AND expires_at > CURRENT_TIMESTAMP
		ORDER BY created_at DESC
		LIMIT 1
	`, email, otp).Scan(&otpID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{"Kode OTP Tidak Sesuai"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "otp_valid"})
}

func (h *AuthHandler) confirmPasswordReset(w http.ResponseWriter, r *http.Request) {
	var req ResetPasswordConfirmInput
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	otp := strings.TrimSpace(req.OTP)
	if email == "" || otp == "" || req.NewPassword == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"email, otp, and new_password are required"})
		return
	}
	if len(req.NewPassword) < 8 {
		writeJSON(w, http.StatusBadRequest, errorResponse{"password must be at least 8 characters"})
		return
	}

	tx, err := h.db.BeginTx(r.Context(), pgx.TxOptions{})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to start password reset"})
		return
	}
	defer tx.Rollback(r.Context())

	var otpID, userID string
	if err := tx.QueryRow(r.Context(), `
		SELECT id::text, user_id::text
		FROM password_reset_otps
		WHERE email = $1 AND otp_code = $2 AND used = FALSE AND expires_at > CURRENT_TIMESTAMP
		ORDER BY created_at DESC
		LIMIT 1
		FOR UPDATE
	`, email, otp).Scan(&otpID, &userID); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{"Kode OTP Tidak Sesuai"})
		return
	}

	newHash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to secure password"})
		return
	}

	if _, err := tx.Exec(r.Context(), `
		UPDATE users SET password_hash = $1, updated_at = CURRENT_TIMESTAMP WHERE user_id = $2
	`, string(newHash), userID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to update password"})
		return
	}

	if _, err := tx.Exec(r.Context(), `UPDATE password_reset_otps SET used = TRUE WHERE id = $1`, otpID); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to finalize OTP"})
		return
	}

	if err := tx.Commit(r.Context()); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to commit password reset"})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "password_reset"})
}

func sendRegisterOTPEmail(toEmail, otp string) (bool, error) {
	host := strings.TrimSpace(os.Getenv("SMTP_HOST"))
	user := strings.TrimSpace(os.Getenv("SMTP_USER"))
	pass := strings.TrimSpace(os.Getenv("SMTP_PASS"))
	if host == "" || user == "" || pass == "" {
		return false, nil
	}
	port := strings.TrimSpace(os.Getenv("SMTP_PORT"))
	if port == "" {
		port = "587"
	}
	from := strings.TrimSpace(os.Getenv("SMTP_FROM"))
	if from == "" {
		from = user
	}

	subject := "Persetujuan Pembuatan Akun Sakoe (Kode OTP)"
	body := fmt.Sprintf(
		"Halo,\r\n\r\nKode persetujuan (OTP) untuk membuat akun Sakoe kamu adalah:\r\n\r\n%s\r\n\r\nKode ini berlaku selama 5 menit. Jangan bagikan kode ini kepada siapa pun.\r\n\r\nSalam,\r\nTim Sakoe",
		otp,
	)
	msg := []byte(
		"From: " + from + "\r\n" +
			"To: " + toEmail + "\r\n" +
			"Subject: " + subject + "\r\n" +
			"MIME-Version: 1.0\r\n" +
			"Content-Type: text/plain; charset=\"UTF-8\"\r\n\r\n" +
			body + "\r\n",
	)

	auth := smtp.PlainAuth("", user, pass, host)
	if err := smtp.SendMail(host+":"+port, auth, from, []string{toEmail}, msg); err != nil {
		return true, err
	}
	return true, nil
}

func (h *AuthHandler) requestRegisterOTP(w http.ResponseWriter, r *http.Request) {
	var req ResetPasswordRequestInput
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" || !strings.Contains(email, "@") {
		writeJSON(w, http.StatusBadRequest, errorResponse{"email tidak valid"})
		return
	}

	var exists bool
	if err := h.db.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM users WHERE email = $1)`, email).Scan(&exists); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"gagal memeriksa email"})
		return
	}
	if exists {
		writeJSON(w, http.StatusConflict, errorResponse{"Email sudah terdaftar"})
		return
	}

	otp, err := generateSixDigitOTP()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to generate OTP"})
		return
	}

	expiresAt := time.Now().UTC().Add(5 * time.Minute)
	if _, err := h.db.Exec(r.Context(), `
		INSERT INTO email_verification_otps (email, otp_code, expires_at, used)
		VALUES ($1, $2, $3, FALSE)
	`, email, otp, expiresAt); err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{"failed to save OTP"})
		return
	}

	emailConfigured, mailErr := sendRegisterOTPEmail(email, otp)
	if mailErr != nil {
		log.Printf("Failed to send register OTP email to %s: %v", email, mailErr)
		writeJSON(w, http.StatusInternalServerError, errorResponse{"gagal mengirim email persetujuan"})
		return
	}

	resp := map[string]any{
		"status":             "otp_sent",
		"expires_in_seconds": 300,
		"email_sent":         emailConfigured,
	}
	if !emailConfigured {
		resp["otp_preview"] = otp
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *AuthHandler) verifyRegisterOTP(w http.ResponseWriter, r *http.Request) {
	var req ResetPasswordVerifyInput
	if err := decodeJSON(w, r, &req); err != nil {
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	otp := strings.TrimSpace(req.OTP)
	if email == "" || otp == "" {
		writeJSON(w, http.StatusBadRequest, errorResponse{"email and otp are required"})
		return
	}

	var otpID string
	if err := h.db.QueryRow(r.Context(), `
		SELECT id::text
		FROM email_verification_otps
		WHERE email = $1 AND otp_code = $2 AND used = FALSE AND expires_at > CURRENT_TIMESTAMP
		ORDER BY created_at DESC
		LIMIT 1
	`, email, otp).Scan(&otpID); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{"Kode persetujuan (OTP) tidak sesuai"})
		return
	}

	_, _ = h.db.Exec(r.Context(), `UPDATE email_verification_otps SET used = TRUE WHERE id = $1`, otpID)
	writeJSON(w, http.StatusOK, map[string]string{"status": "email_verified"})
}

func (h *AuthHandler) createToken(user AuthUser) (string, error) {
	claims := jwt.MapClaims{
		"sub":   user.ID,
		"email": user.Email,
		"role":  user.Role,
		"exp":   time.Now().Add(7 * 24 * time.Hour).Unix(),
		"iat":   time.Now().Unix(),
	}

	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(h.jwtSecret)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{"invalid JSON request body"})
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, errorResponse{"request body must contain one JSON object"})
		return errors.New("unexpected trailing JSON")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
