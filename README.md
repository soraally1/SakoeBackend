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
