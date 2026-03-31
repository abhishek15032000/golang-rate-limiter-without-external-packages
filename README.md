# API Rate Limiting

A Go REST API middleware built with **Echo** and **GORM** that implements **per-API-key rate limiting** using a fixed window counter stored in PostgreSQL.

---

## Tech Stack

| Layer         | Library                                      |
|---------------|----------------------------------------------|
| Web Framework | [Echo v4](https://echo.labstack.com/)        |
| ORM           | [GORM](https://gorm.io/) + pgx driver        |
| Database      | PostgreSQL                                   |
| Container     | Docker & Docker Compose                      |

---

## How the Rate Limiter Works (The Idea)

This implements the **Fixed Window Counter** algorithm. The core idea is:

> *Each API key gets a counter. That counter lives for a fixed duration (the "window"). Every request increments it. Once it hits the limit, further requests are rejected until the window expires and the counter resets.*

### Step-by-step walkthrough of `RateLimiter`

```
Incoming Request
      │
      ▼
Read X-API-Key header ──── missing? ──► 401 Unauthorized
      │ (has key)
      ▼
Look up key in rate_limits table
      │
      ├── DB error (real error) ──────────────────► 500 Internal Server Error
      │
      ├── Record NOT found  ─────┐
      │                          ├── Reset window: Count=1, WindowStart=now ──► Allow ✅
      └── Window EXPIRED ────────┘
      │                          (now - WindowStart >= window duration)
      │
      │ (record exists AND window still active)
      │
      ├── Count >= limit ──────────────────────────► 429 Too Many Requests ❌
      │                                              + Retry-After header
      │
      └── Count < limit ── increment Count, save ──► Allow ✅
```

### What "Fixed Window" means visually

```
Window: 60 seconds, Limit: 3 requests

Timeline ──────────────────────────────────────────────────────►
  |-- Window 1 (0s–60s) ─────────────|-- Window 2 (60s–120s) --|
  req1 ✅ Count=1
       req2 ✅ Count=2
            req3 ✅ Count=3
                 req4 ❌ BLOCKED (Count=3, limit reached)
                      req5 ❌ BLOCKED
                                       req6 ✅ Count=1 (reset!)
```

### The two "reset" conditions

```go
if err == gorm.ErrRecordNotFound || now.Sub(rl.WindowStart) >= window {
```

- `gorm.ErrRecordNotFound` → first time this API key has ever made a request → create a fresh record
- `now.Sub(rl.WindowStart) >= window` → the 60s (or whatever duration) window has elapsed → reset the counter

Both lead to the same outcome: `Count=1`, `WindowStart=now`, request is allowed.

### The `Retry-After` header

```go
retryAfter := int(window.Seconds()) - int(now.Sub(rl.WindowStart).Seconds())
```

This tells the client exactly **how many seconds until their window resets**:
- If your window is 60s and 40s have passed → `Retry-After: 20`
- Client knows to wait 20 seconds before trying again

---

## Data Model

### `User`
Represents a registered API consumer with an associated API key.
```go
type User struct {
    ID        uint
    Name      string
    APIKey    string    // unique, used as the identity for rate limiting
    CreatedAt time.Time
}
```

### `RateLimit`
One row per API key. Acts as the rate-counting ledger.
```go
type RateLimit struct {
    Key         string    // PK — the API key string itself
    Count       int       // how many requests made in current window
    WindowStart time.Time // when the current window began
    CreatedAt   time.Time
    UpdatedAt   time.Time
}
```

---

## Getting Started

### 1. Environment variables
Create a `.env` file in the root of the project with your database and app configuration:
```env
# App config
DATABASE_URL=postgres://postgres:1234@postgres:5432/testdb?sslmode=disable

# Postgres container config
POSTGRES_USER=postgres
POSTGRES_PASSWORD=1234
POSTGRES_DB=testdb
```

### 2. Run with Docker Compose
Ensure you have Docker installed, then run:
```bash
docker compose up --build -d
```
This multi-stage setup builds the API and starts it alongside a PostgreSQL container automatically.

### 3. Register a user and get an API key
```bash
curl -X POST http://localhost:8080/signup \
  -H "Content-Type: application/json" \
  -d '{"name": "Alice"}'
```
Response:
```json
{
  "api_key": "API-a1b2c3d4e5f6...",
  "message": "User Created Successfully"
}
```

### 4. Call a rate-limited endpoint
```bash
curl http://localhost:8080/data \
  -H "X-API-Key: API-a1b2c3d4e5f6..."
```

When limit is hit (more than 15 requests in 15 seconds):
```json
{
  "error": "rate limit exceeded",
  "retry_after": 14,
  "status": 403
}
```

---

## Further Improvements

### 1. The Boundary-Burst Problem (Fixed Window Flaw)

The fixed window algorithm has a known weakness: a client can **double their effective rate** by bursting at window boundaries.

```
Window: 60s (0s–60s), Limit: 10

  t=59s → 10 requests ✅ (fills window 1)
  t=61s → 10 requests ✅ (new window 2 resets)

Result: 20 requests in 2 seconds — 2× the intended limit!
```

**Solution: Sliding Window Log** — instead of a counter per window, store a timestamp for every request. On each incoming request, count how many timestamps fall within the last `window` duration and discard old ones.

```
Timestamps stored: [t-55s, t-40s, t-20s, t-5s]
On new request: count entries where entry > now - 60s
If count < limit → allow, append timestamp
```

**Trade-off:** Uses more memory/storage (one entry per request), but perfectly accurate.

---

### 2. Sliding Window Counter (Best of Both Worlds)

A middle ground between fixed window (cheap) and sliding log (accurate). Uses **two fixed windows** — current and previous — and interpolates:

```
effectiveCount = previousCount × (1 - elapsed/window) + currentCount
```

For example, if 40s into a 60s window:
- Weight of previous window = `(60-40)/60 = 0.33`
- Effective count = `prev × 0.33 + current`

This is how **Cloudflare, Redis rate-limiter libs** work in practice.

---

### 3. In-Memory Rate Limiting with Redis

Currently, every single request hits the PostgreSQL database twice (read + write). At high traffic, this is a bottleneck.

**Redis** solves this with atomic operations designed for exactly this use case:

```
-- Fixed window with Redis (pseudo-Redis commands)
INCR "ratelimit:{api_key}:{window_timestamp}"
EXPIRE "ratelimit:{api_key}:{window_timestamp}" 60
```

Or with a Lua script (atomic read-increment-check):
```lua
local count = redis.call('INCR', key)
if count == 1 then redis.call('EXPIRE', key, window) end
return count
```

**Why Redis is better here:**
| | PostgreSQL (current) | Redis |
|---|---|---|
| Latency per op | ~1–5ms | ~0.1ms |
| Concurrent safety | Needs transactions | Atomic by default |
| TTL / expiry | Manual (`WindowStart`) | Native `EXPIRE` |
| Horizontal scale | Hard | Easy (Redis Cluster) |

---

### 4. Token Bucket Algorithm

The fixed window is "bursty" — you can use all 10 tokens in the first second of the window. **Token Bucket** is smoother:

> Tokens are added to a bucket at a steady rate (e.g., 1 token/sec). Each request consumes 1 token. If the bucket is empty, the request is rejected.

```
Bucket capacity: 10 tokens
Refill rate: 1 token/second

t=0:   bucket=10 → 5 requests → bucket=5
t=3:   bucket=8  → 8 requests → bucket=0
t=4:   bucket=1  → 1 request  → bucket=0
t=4.5: bucket=0  → request ❌ BLOCKED
```

This is what **AWS API Gateway** and **Stripe's rate limiter** use.

---

### 5. Per-Route / Per-User-Tier Limits

Currently one global limiter applies to all routes. A production system would have:

```go
// Different limits for different routes
e.GET("/free/data",    handler, RateLimiter(db, 10, time.Minute, 429))
e.GET("/premium/data", handler, RateLimiter(db, 1000, time.Minute, 429))

// Or different limits per user tier stored in the User table
tier := getUserTier(apiKey) // "free" | "pro" | "enterprise"
limit := tierLimits[tier]   // 10 | 100 | 10000
```

---

### 6. Race Condition (Current Bug)

The current implementation has a **TOCTOU (Time-of-Check-Time-of-Use) race condition**:

```
Client A reads Count=9  (limit=10)
Client B reads Count=9  (limit=10)
Client A writes Count=10 ✅
Client B writes Count=10 ✅  ← both got in! Limit was violated.
```

**Fix:** Use a PostgreSQL atomic upsert:

```sql
INSERT INTO rate_limits (key, count, window_start)
VALUES (?, 1, ?)
ON CONFLICT (key) DO UPDATE
  SET count = rate_limits.count + 1,
      updated_at = now()
  WHERE rate_limits.window_start > now() - interval '60 seconds'
RETURNING count;
```

Or use `SELECT FOR UPDATE` to lock the row before reading.

---

## License

MIT
