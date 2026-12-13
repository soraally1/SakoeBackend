package server

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NewPool configures and validates a serverless-safe PostgreSQL connection pool.
func NewPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}

	// Simple protocol avoids prepared-statement collisions behind PgBouncer / Supabase Transaction Pooler (:6543).
	config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	config.MaxConns = 4
	config.MaxConnIdleTime = 30 * time.Second
	config.MaxConnLifetime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}

	return pool, nil
}

// EnsureSchema creates required extensions, tables, and indexes if missing.
func EnsureSchema(ctx context.Context, pool *pgxpool.Pool) error {
	enumAdditions := map[string][]string{
		"tx_type":      {"DIRECT_PAYMENT", "QR_PAYMENT", "SPLIT_BILL"},
		"user_role":    {"MERCHANT"},
		"qr_type":      {"STATIC", "DYNAMIC", "SPLIT_BILL"},
		"qr_status":    {"USED", "EXPIRED", "REVOKED"},
		"split_status": {"PENDING", "CONFIRMED", "COMPLETED"},
		"pay_status":   {"FAILED"},
	}
	for enumName, values := range enumAdditions {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_type WHERE typname = $1)`, enumName).Scan(&exists); err == nil && exists {
			for _, val := range values {
				if _, err := pool.Exec(ctx, `ALTER TYPE `+enumName+` ADD VALUE IF NOT EXISTS '`+val+`'`); err != nil {
					return err
				}
			}
		}
	}

	_, err := pool.Exec(ctx, `
		CREATE EXTENSION IF NOT EXISTS pgcrypto;

		CREATE TABLE IF NOT EXISTS users (
			user_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			username VARCHAR(255) NOT NULL UNIQUE,
			email VARCHAR(255) NOT NULL UNIQUE,
			password_hash VARCHAR(255) NOT NULL,
			role VARCHAR(25) NOT NULL DEFAULT 'USER',
			is_merchant BOOLEAN NOT NULL DEFAULT FALSE,
			balance BIGINT NOT NULL DEFAULT 0,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_access_at TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_users_email ON users (email);

		CREATE TABLE IF NOT EXISTS update_saldo (
			adjustment_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			user_id UUID NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
			admin_id UUID REFERENCES users(user_id) ON DELETE SET NULL,
			payment_method VARCHAR,
			proof_url VARCHAR,
			amount BIGINT NOT NULL CHECK (amount > 0),
			balance_before BIGINT NOT NULL,
			balance_after BIGINT NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_update_saldo_user ON update_saldo (user_id);
		CREATE INDEX IF NOT EXISTS idx_update_saldo_created ON update_saldo (created_at DESC);

		CREATE TABLE IF NOT EXISTS split_bills (
			split_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			host_id UUID NOT NULL REFERENCES users(user_id) ON DELETE RESTRICT,
			receiver_id UUID NOT NULL REFERENCES users(user_id) ON DELETE RESTRICT,
			total_amount BIGINT NOT NULL CHECK (total_amount > 0),
			status VARCHAR(20) NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'CONFIRMED', 'COMPLETED', 'CANCELLED')),
			confirmed_at TIMESTAMP,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_split_bills_host_created
			ON split_bills (host_id, created_at DESC);
		CREATE INDEX IF NOT EXISTS idx_split_bills_receiver_created
			ON split_bills (receiver_id, created_at DESC);

		CREATE TABLE IF NOT EXISTS split_participants (
			participant_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			split_id UUID NOT NULL REFERENCES split_bills(split_id) ON DELETE CASCADE,
			user_id UUID NOT NULL REFERENCES users(user_id) ON DELETE RESTRICT,
			invite_status VARCHAR(20) NOT NULL DEFAULT 'PENDING' CHECK (invite_status IN ('PENDING', 'ACCEPTED', 'DECLINED')),
			amount BIGINT NOT NULL CHECK (amount > 0),
			pay_status VARCHAR(20) NOT NULL DEFAULT 'UNPAID' CHECK (pay_status IN ('UNPAID', 'PAID', 'FAILED')),
			transaction_id UUID,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE (split_id, user_id)
		);

		CREATE INDEX IF NOT EXISTS idx_split_participants_split
			ON split_participants (split_id);
		CREATE INDEX IF NOT EXISTS idx_split_participants_user_created
			ON split_participants (user_id, created_at DESC);

		CREATE TABLE IF NOT EXISTS qr_codes (
			qr_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			token VARCHAR(64) NOT NULL UNIQUE,
			owner_id UUID NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
			type VARCHAR(30) NOT NULL CHECK (type IN ('STATIC', 'DYNAMIC', 'SPLIT_BILL')),
			amount BIGINT CHECK (amount IS NULL OR amount > 0),
			split_id UUID,
			status VARCHAR(20) NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'USED', 'EXPIRED', 'REVOKED')),
			expires_at TIMESTAMP,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_qr_codes_owner_created
			ON qr_codes (owner_id, created_at DESC);
		CREATE INDEX IF NOT EXISTS idx_qr_codes_token
			ON qr_codes (token);

		CREATE TABLE IF NOT EXISTS transactions (
			transaction_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			sender_id UUID NOT NULL REFERENCES users(user_id) ON DELETE RESTRICT,
			receiver_id UUID NOT NULL REFERENCES users(user_id) ON DELETE RESTRICT,
			amount BIGINT NOT NULL CHECK (amount > 0),
			type VARCHAR(50) NOT NULL CHECK (type IN ('DIRECT_PAYMENT', 'QR_PAYMENT', 'SPLIT_BILL')),
			note TEXT,
			status VARCHAR(20) NOT NULL DEFAULT 'SUCCESS',
			qr_id UUID REFERENCES qr_codes(qr_id) ON DELETE SET NULL,
			split_id UUID,
			idempotency_key VARCHAR(255),
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			CHECK (sender_id <> receiver_id)
		);

		ALTER TABLE transactions
			ADD COLUMN IF NOT EXISTS note TEXT;
		ALTER TABLE transactions
			ADD COLUMN IF NOT EXISTS status VARCHAR(20) NOT NULL DEFAULT 'SUCCESS';
		ALTER TABLE transactions
			ADD COLUMN IF NOT EXISTS qr_id UUID REFERENCES qr_codes(qr_id) ON DELETE SET NULL;
		ALTER TABLE transactions
			ADD COLUMN IF NOT EXISTS split_id UUID;
		ALTER TABLE transactions
			ADD COLUMN IF NOT EXISTS idempotency_key VARCHAR(255);

		DO $$
		BEGIN
			IF EXISTS (
				SELECT 1
				FROM information_schema.columns
				WHERE table_schema = current_schema()
				  AND table_name = 'transactions'
				  AND column_name = 'type'
				  AND data_type IN ('character varying', 'text')
			) THEN
				ALTER TABLE transactions DROP CONSTRAINT IF EXISTS transactions_type_check;
				ALTER TABLE transactions
					ADD CONSTRAINT transactions_type_check
					CHECK (type IN ('DIRECT_PAYMENT', 'QR_PAYMENT', 'SPLIT_BILL'));
			END IF;
		END $$;

		CREATE SEQUENCE IF NOT EXISTS sakoe_number_seq START WITH 230100001;
		ALTER TABLE users ADD COLUMN IF NOT EXISTS sakoe_number VARCHAR(20);
		ALTER TABLE users ALTER COLUMN sakoe_number SET DEFAULT nextval('sakoe_number_seq')::text;
		UPDATE users SET sakoe_number = nextval('sakoe_number_seq')::text WHERE sakoe_number IS NULL;
		CREATE UNIQUE INDEX IF NOT EXISTS idx_users_sakoe_number ON users (sakoe_number);

		ALTER TABLE users ALTER COLUMN created_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE users ALTER COLUMN updated_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE update_saldo ALTER COLUMN created_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE split_bills ALTER COLUMN created_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE split_bills ALTER COLUMN updated_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE split_participants ALTER COLUMN created_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE split_participants ALTER COLUMN updated_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE qr_codes ALTER COLUMN created_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE transactions ALTER COLUMN created_at SET DEFAULT CURRENT_TIMESTAMP;
		ALTER TABLE transactions ALTER COLUMN idempotency_key SET DEFAULT gen_random_uuid()::text;

		CREATE TABLE IF NOT EXISTS email_verification_otps (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			email VARCHAR(255) NOT NULL,
			otp_code VARCHAR(10) NOT NULL,
			expires_at TIMESTAMP NOT NULL,
			used BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_email_verification_otps_email
			ON email_verification_otps (email, created_at DESC);

		ALTER TABLE split_participants DROP CONSTRAINT IF EXISTS split_participants_amount_check;
		ALTER TABLE split_participants ADD CONSTRAINT split_participants_amount_check CHECK (amount >= 0);

		CREATE TABLE IF NOT EXISTS password_reset_otps (
			id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
			user_id UUID NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
			email VARCHAR(255) NOT NULL,
			otp_code VARCHAR(10) NOT NULL,
			expires_at TIMESTAMP NOT NULL,
			used BOOLEAN NOT NULL DEFAULT FALSE,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE INDEX IF NOT EXISTS idx_password_reset_otps_email
			ON password_reset_otps (email, created_at DESC);

		CREATE INDEX IF NOT EXISTS idx_transactions_sender_created
			ON transactions (sender_id, created_at DESC);
		CREATE INDEX IF NOT EXISTS idx_transactions_receiver_created
			ON transactions (receiver_id, created_at DESC);
		CREATE UNIQUE INDEX IF NOT EXISTS idx_transactions_idempotency_key
			ON transactions (idempotency_key)
			WHERE idempotency_key IS NOT NULL;
		CREATE INDEX IF NOT EXISTS idx_transactions_qr_id
			ON transactions (qr_id)
			WHERE qr_id IS NOT NULL;
	`)
	return err
}
