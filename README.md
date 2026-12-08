# Sakoe Backend

Go HTTP backend for user registration, login, and protected admin operations using PostgreSQL.

## Local Development

Create an uncommitted `.env` file (ignored by Git) with your local or Supabase PostgreSQL credentials:

```env
DATABASE_URL=postgresql://postgres:password@localhost:5432/sakoe
JWT_SECRET=replace-with-a-long-random-secret
PORT=8080
CORS_ORIGIN=*
```

Start the server:

```bash
go mod tidy
go run ./cmd/server
```

The server creates the required `pgcrypto` extension, `users` table, and `update_saldo` table on startup.

## Deploy to Vercel

This project includes a Vercel Go serverless entrypoint at `api/index.go` and rewrite rules in `vercel.json`.

### 1. Set Environment Variables in Vercel

In **Vercel Project Settings -> Environment Variables**, add:

- `DATABASE_URL` — Use your **Supabase Transaction Pooler** connection string (port `6543`, IPv4-compatible for Vercel serverless) instead of the direct IPv6-only `db.*.supabase.co:5432` host.
- `JWT_SECRET` — A long, random production secret string.
- `CORS_ORIGIN` *(optional)* — Allowed frontend origin (defaults to `*`).

### 2. Deploy

- **GitHub Integration**: Import `SakoeBackend` in Vercel and deploy from the `Production` branch (Vercel automatically detects `api/index.go` and `go.mod`).
- **Vercel CLI**:

```bash
vercel --prod
```

## API

### Root & Health

- `GET /` — Returns service status (`{"service":"sakoe-backend","status":"ok"}`)
- `GET /api/health` — Returns health check (`{"status":"ok"}`)

### Register

`POST /api/auth/register`

```json
{
  "username": "aldi",
  "email": "aldi@example.com",
  "password": "password123",
  "role": "USER",
  "is_merchant": false
}
```

### Login

`POST /api/auth/login`

```json
{
  "email": "aldi@example.com",
  "password": "password123"
}
```

Both authentication endpoints return a JWT and the public user profile.

## Admin API

All admin endpoints require:

```http
Authorization: Bearer <jwt-token>
```

The JWT user must have `role: ADMIN`.

- `GET /api/admin/stats` - total, merchant, admin, and user-account counts
- `GET /api/admin/users` - list all users
- `GET /api/admin/users/{id}` - get one user
- `PATCH /api/admin/users/{id}` - update `role` and/or `is_merchant`
- `POST /api/admin/users/{id}/topup` - add balance and record an audit adjustment
- `DELETE /api/admin/users/{id}` - delete a user

Top-up request:

```json
{
  "amount": 50000,
  "payment_method": "BANK_TRANSFER",
  "proof_url": "https://example.com/payment-proof.jpg"
}
```

The amount must be greater than zero. The balance update and `update_saldo` audit record are committed atomically.

Public registration accepts only `USER` or `MERCHANT`; `ADMIN` role assignment is restricted to authenticated admin operations.
