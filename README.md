# Sakoe Backend

Go HTTP backend for user registration and login using PostgreSQL.

## Environment

Copy `.env.example` to `.env` and set the database URL and JWT secret:

```env
DATABASE_URL=postgresql://postgres:password@localhost:5432/sakoe
JWT_SECRET=replace-with-a-long-random-secret
PORT=8080
```

Start the server:

```powershell
go mod tidy
go run .
```

The server creates the required `pgcrypto` extension and `users` table on startup.

## API

### Health

`GET /api/health`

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
