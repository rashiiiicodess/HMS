# Technical Implementation Plan — Hospital Management System (HMS)

**Repository:** `github.com/rashiiiicodess/HMS`  
**PRD Reference:** [PRD.md](./PRD.md)  
**Stack:** Go 1.24+ · Echo v4 · PostgreSQL 16 (`pgx/v5`, `sqlc`, `tern`) · Redis + Asynq · Clerk Auth · Resend · Zerolog · New Relic · OpenAPI · Testcontainers · k6

---

## 1. Goal Description

Translate the HMS OPD v1 PRD into a **production-grade, modular Go backend** built on top of the existing `apps/backend` architecture. The implementation prioritizes:
- Strict separation of concerns across HTTP transport, business logic, type-safe SQL (`sqlc`), and async background workers (`asynq`).
- Database-level correctness guarantees (zero double-booked slots, zero negative stock, atomic queue tokens, immutable audit logs).
- Enforceable least-privilege RBAC across all 6 roles (`ADMIN`, `RECEPTIONIST`, `NURSE`, `DOCTOR`, `PHARMACIST`, `PATIENT`), including immediate revocation for deactivated staff.
- Testable concurrency behavior verified with `testcontainers-go`, `go test -race`, and `k6`.

---

## 2. Project Folder Structure

Mapped directly onto the existing `HMS` monorepo (`apps/backend/`):

```text
HMS/
├── docs/
│   ├── PRD.md                         # Product Requirements Document
│   └── TECHNICAL_PLAN.md              # This technical implementation plan
└── apps/backend/
    ├── cmd/
    │   └── hms/
    │       └── main.go                # Entry point: config, DB, Redis, server, workers, graceful shutdown
    ├── sqlc.yaml                      # sqlc code-generation config (pgx/v5 target)
    ├── Taskfile.yml                   # Dev tasks: run, sqlc:gen, migrations:new/up, test, tidy
    ├── internal/
    │   ├── config/                    # Env loading (HMS_*), validation, observability config
    │   ├── database/
    │   │   ├── database.go            # pgxpool setup & health check
    │   │   ├── migrator.go            # tern migration runner
    │   │   ├── migrations/            # Versioned SQL migrations (001_setup.sql, 002_core_hms.sql, ...)
    │   │   ├── queries/               # Hand-written .sql files grouped by domain (input for sqlc)
    │   │   │   ├── users.sql
    │   │   │   ├── departments.sql
    │   │   │   ├── schedules.sql
    │   │   │   ├── patients.sql
    │   │   │   ├── appointments.sql
    │   │   │   ├── clinical.sql       # vitals, consultations, prescriptions
    │   │   │   ├── pharmacy.sql       # medicines, batches, dispense_records
    │   │   │   └── audit.sql
    │   │   └── sqlc/                  # Generated type-safe Go query code (do not edit manually)
    │   ├── model/                     # Domain entities, enums, state machine rules, DTOs
    │   ├── repository/                # Thin wrappers over sqlc + transaction helper (WithTx)
    │   ├── service/                   # Core business logic & transaction orchestration
    │   │   ├── auth.go
    │   │   ├── admin.go
    │   │   ├── department.go
    │   │   ├── schedule.go
    │   │   ├── patient.go
    │   │   ├── appointment.go
    │   │   ├── vitals.go
    │   │   ├── consultation.go
    │   │   ├── pharmacy.go
    │   │   └── audit.go
    │   ├── handler/                   # HTTP handlers (Echo): parse, validate, call service, serialize DTO
    │   │   ├── base.go
    │   │   ├── health.go
    │   │   ├── openapi.go
    │   │   ├── auth.go
    │   │   ├── admin.go
    │   │   ├── department.go
    │   │   ├── schedule.go
    │   │   ├── patient.go
    │   │   ├── appointment.go
    │   │   ├── clinical.go            # nurse vitals + doctor consultations/prescriptions
    │   │   ├── pharmacy.go
    │   │   └── stream.go              # SSE endpoint for live OPD queue updates
    │   ├── middleware/
    │   │   ├── auth.go                # Clerk JWT verification + DB active-status check
    │   │   ├── rbac.go                # RequireRole(...) & resource ownership guards
    │   │   ├── idempotency.go         # Idempotency-Key handling for booking & dispensing
    │   │   ├── rate_limit.go
    │   │   ├── request_id.go
    │   │   ├── context.go
    │   │   ├── tracing.go
    │   │   └── global.go
    │   ├── router/                    # Route registration grouped by /api/v1/*
    │   ├── events/                    # Redis Pub/Sub publisher + SSE subscriber hub
    │   ├── lib/
    │   │   ├── email/                 # Resend client & HTML templates
    │   │   ├── job/                   # Asynq server, task definitions, handlers, scheduler
    │   │   └── utils/                 # Timezone, pagination cursor, hashing helpers
    │   ├── errs/ & sqlerr/            # Typed HTTP errors & pgx error mapping (e.g., 23505 -> 409)
    │   ├── logger/                    # Structured zerolog setup
    │   ├── validation/                # go-playground/validator helpers
    │   ├── server/                    # Echo server & lifecycle orchestration
    │   └── testing/                   # Testcontainers Postgres/Redis fixtures & helpers
    ├── static/                        # OpenAPI JSON + Swagger UI
    └── templates/emails/              # HTML email templates (booking, 24h reminder, cancellation, Rx)
```

---

## 3. Modular Layered Code Architecture

Each layer has **one strict responsibility** and only communicates downward (never skipping layers or importing HTTP types into business logic).

```mermaid
flowchart LR
    Client["Client (Web / Mobile)"] --> MW["Middleware\n(Auth, Active Check, RBAC, Idempotency)"]
    MW --> Handler["HTTP Transport\n(internal/handler)"]
    Handler --> Service["Domain Business Logic\n(internal/service)"]
    Service --> Repo["Repository + sqlc\n(internal/repository + database/sqlc)"]
    Repo --> PG[("PostgreSQL 16")]
    Service --> Events["Redis Pub/Sub\n(internal/events)"]
    Events --> SSE["SSE Stream\n(/api/v1/stream/queue)"]
    Service --> Queue["Asynq Producer\n(internal/lib/job)"]
    Queue --> Redis[("Redis")]
    Redis --> Worker["Async Workers\n(Asynq Server)"]
    Worker --> Resend["Resend Email API"]
    Worker --> PG
```

### Layer Contracts
1. **HTTP Transport (`handler/` + `router/` + `middleware/`):**
   - Verifies Clerk JWT, checks `users.status = 'ACTIVE'`, enforces role via `RequireRole(...)`.
   - Parses path/query/JSON body, runs struct validation, extracts `Idempotency-Key`, request ID, and IP.
   - Calls a single service method and maps typed errors (`errs`) to HTTP status codes (`400`, `401`, `403`, `404`, `409`, `422`, `500`).
   - Returns **role-specific DTOs** (e.g., `TriagePatientDTO` for nurses never includes history/prescriptions).
   - **Never** contains SQL, transaction logic, or business rules.

2. **Domain Business Logic (`service/` + `model/`):**
   - Enforces appointment state machine transitions, late-arrival grace window, doctor cancellation rules, FEFO selection, and immutability of completed consultations.
   - Coordinates multi-table operations via `repo.WithTx(ctx, func(q *sqlc.Queries) error { ... })`.
   - Emits Redis Pub/Sub events and enqueues Asynq jobs **only after the DB transaction commits**.
   - Writes append-only entries to `audit_logs` for every sensitive read/write.

3. **Database Queries (`repository/` + `database/queries/` + `database/sqlc/`):**
   - All SQL queries live in `.sql` files and are compiled into type-safe Go code via **`sqlc`** using `pgx/v5` (zero runtime ORM magic, compile-time query safety).
   - `sqlerr` translates PostgreSQL errors cleanly (e.g., `23505` unique violation → `409 Conflict`, `23514` check violation → `409 Conflict`).
   - Schema changes are strictly managed via versioned `tern` migrations.

4. **Asynchronous Background Workers (`internal/lib/job/`):**
   - Runs **Asynq** workers backed by Redis for non-blocking side effects and scheduled jobs:
     - `email:appointment_booked` (immediate)
     - `email:appointment_reminder_24h` (scheduled at `slot_start - 24h`)
     - `email:appointment_rescheduled` (immediate)
     - `email:appointment_cancelled` (immediate, with doctor reason)
     - `email:prescription_ready` (immediate after consultation `COMPLETED`)
     - `pharmacy:low_stock_digest` (cron: daily)
     - `appointments:eod_no_show_cleanup` (cron: end of clinic day in hospital timezone)
   - Configured with exponential backoff retries, timeouts, and dead-letter visibility.

---

## 4. API Endpoint Specification

Base path: `/api/v1` · Auth: `Authorization: Bearer <clerk_jwt>` (except `/healthz`, `/readyz`, `/webhooks/clerk`).

### 4.1 Authentication & Onboarding
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `POST` | `/webhooks/clerk` | Signed Clerk webhook | Syncs user creation (`PATIENT` default or accepting staff invite) & account linking |
| `GET` | `/auth/me` | Any active user | Returns authenticated user profile, role, and department/patient summary |

### 4.2 Admin & Staff Governance
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `POST` | `/admin/staff/invites` | `ADMIN` | Invite staff (`DOCTOR`, `NURSE`, `RECEPTIONIST`, `PHARMACIST`); sets `INVITED` status + sends Clerk invite |
| `GET` | `/admin/staff` | `ADMIN` | List staff with filters (`role`, `department_id`, `status`) & cursor pagination |
| `PATCH` | `/admin/staff/:id` | `ADMIN` | Update staff metadata / doctor department |
| `POST` | `/admin/staff/:id/deactivate` | `ADMIN` | Soft-deactivate staff (`DEACTIVATED`), revoke access immediately; preserves all history |
| `POST` | `/admin/staff/:id/reactivate` | `ADMIN` | Reactivate previously deactivated staff account |
| `GET` | `/admin/dashboard/stats` | `ADMIN` | Hospital-wide counts, appointment breakdown, live queue count **per doctor**, pharmacy alert summary |
| `GET` | `/admin/audit-logs` | `ADMIN` | Filterable, cursor-paginated read-only audit trail (`actor_id`, `action`, `resource_type`, date range) |

### 4.3 Departments
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `GET` | `/departments` | Any active user | List active departments (used for narrowing doctors during booking) |
| `POST` | `/admin/departments` | `ADMIN` | Create department |
| `PATCH` | `/admin/departments/:id` | `ADMIN` | Rename / update / deactivate department (blocked if active doctors remain) |

### 4.4 Doctor Schedules & Availability
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `GET` | `/doctors` | Any active user | List doctors (filterable by `department_id`, active only) |
| `POST` | `/admin/doctors/:id/schedules` | `ADMIN` | Configure shift window (`start_time`, `end_time`, `slot_duration_min`, `buffer_min`, `walk_in_buffer`) |
| `PATCH` | `/admin/doctors/:id/schedules/:scheduleId` | `ADMIN` | Update doctor shift rules |
| `POST` | `/admin/doctors/:id/leaves` | `ADMIN` | Block date/time range & optionally trigger bulk cancellation of affected `BOOKED` appointments |
| `GET` | `/doctors/:id/availability?date=YYYY-MM-DD` | Any active user | Returns computed capacity slots (free/booked/blocked) in hospital timezone |

### 4.5 Patient Registration & Demographics
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `POST` | `/patients/walk-in` | `ADMIN`, `RECEPTIONIST` | Create walk-in patient record immediately (`clerk_user_id` nullable; phone required, email optional) |
| `GET` | `/patients` | `ADMIN`, `RECEPTIONIST` | Search patients by phone, email, name, or patient code (cursor paginated) |
| `GET` | `/patients/me` | `PATIENT` | View own profile, allergies, and visit summary |
| `PATCH` | `/patients/me` | `PATIENT` | Update own contact/emergency details & allergies (optimistic lock `version`) |
| `PATCH` | `/patients/:id` | `ADMIN`, `RECEPTIONIST` | Update patient demographics (optimistic lock `version`) |
| `GET` | `/patients/:id/history` | `DOCTOR`, `ADMIN`* | Full past visits, diagnoses & prescriptions (**explicitly `403` for `NURSE`**; audited read) |
| `GET` | `/patients/me/history` | `PATIENT` | Read-only view of own vitals, diagnoses, visits & prescriptions |

### 4.6 Appointment Lifecycle
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `POST` | `/appointments` | `PATIENT`, `RECEPTIONIST`, `ADMIN` | Book slot (**requires `Idempotency-Key`**); enqueues booking confirmation + 24h reminder |
| `GET` | `/appointments` | Role-scoped | List appointments (`PATIENT`: own; `DOCTOR`: own; `RECEPTIONIST`/`ADMIN`: all with filters) |
| `GET` | `/appointments/:id` | Role-scoped | Fetch single appointment detail (ownership checked) |
| `POST` | `/appointments/:id/reschedule` | `PATIENT` (own), `RECEPTIONIST`, `ADMIN` | Atomically move slot; sends reschedule email & invalidates prior 24h reminder |
| `POST` | `/appointments/:id/check-in` | `RECEPTIONIST`, `ADMIN` | Check in patient (applies grace window), atomically assigns daily queue token, publishes SSE event |
| `POST` | `/appointments/:id/cancel` | `PATIENT` (own), `RECEPTIONIST`, `ADMIN` | Cancel appointment (`CANCELLED_BY_PATIENT`); frees slot & publishes SSE event |
| `POST` | `/appointments/:id/doctor-cancel` | `DOCTOR` (own), `ADMIN` | Cancel with required `cancellation_reason` (`CANCELLED_BY_DOCTOR`), frees slot, sends cancellation email, alerts reception via SSE |
| `GET` | `/queue/live` | `ADMIN`, `RECEPTIONIST`, `NURSE`, `DOCTOR` | Snapshot of today's live OPD queue per doctor |
| `GET` | `/stream/queue` | `ADMIN`, `RECEPTIONIST`, `NURSE`, `DOCTOR` | **SSE stream** of real-time queue & status events from Redis Pub/Sub |

### 4.7 Clinical — Vitals, Consultations & Prescriptions
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `GET` | `/triage/queue` | `NURSE` | Returns `TriagePatientDTO[]` (no past history) for `CHECKED_IN` / `IN_VITALS` patients |
| `PUT` | `/appointments/:id/vitals` | `NURSE` | Create/update current visit vitals (optimistic lock `version`); audited write |
| `POST` | `/appointments/:id/ready-for-doctor` | `NURSE` | Marks appointment `READY_FOR_DOCTOR` & broadcasts SSE event |
| `POST` | `/appointments/:id/start-consultation` | `DOCTOR` (own) | Moves `READY_FOR_DOCTOR` → `IN_CONSULTATION` |
| `POST` | `/appointments/:id/complete` | `DOCTOR` (own) | Saves consultation notes, symptoms, diagnosis, follow-up & digital prescription in one DB transaction; locks record & enqueues post-visit Rx email |
| `POST` | `/consultations/:id/addendums` | `DOCTOR` (author) | Append immutable correction/note after consultation completion (audited) |

### 4.8 Pharmacy & Batch Inventory
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `GET` | `/pharmacy/medicines` | `PHARMACIST`, `DOCTOR`, `ADMIN` | Search catalog with aggregated active (non-expired) stock badge |
| `POST` | `/pharmacy/medicines` | `PHARMACIST`, `ADMIN` | Add medicine master entry (name, generic, form, strength, unit, `reorder_level`) |
| `PATCH` | `/pharmacy/medicines/:id` | `PHARMACIST`, `ADMIN` | Update medicine metadata / `reorder_level` |
| `POST` | `/pharmacy/medicines/:id/batches` | `PHARMACIST`, `ADMIN` | Restock as a new batch (`batch_number`, `expiry_date`, `quantity`) |
| `GET` | `/pharmacy/alerts` | `PHARMACIST`, `ADMIN` | Low-stock medicines (`<= reorder_level`) & batches expiring within 30 days |
| `GET` | `/pharmacy/prescriptions` | `PHARMACIST` | Prescription queue (`PENDING`, `PARTIALLY_DISPENSED`, `DISPENSED`, `FULFILLED_EXTERNALLY`) |
| `POST` | `/pharmacy/prescriptions/:id/dispense` | `PHARMACIST` | Full/partial FEFO dispensing (**requires `Idempotency-Key`**; DB transaction with `FOR UPDATE`) |
| `POST` | `/pharmacy/prescriptions/:id/mark-external` | `PHARMACIST` | Marks prescription `FULFILLED_EXTERNALLY` (no stock deducted) |

---

## 5. Core Technical Challenges & Engineering Solutions

### Challenge 1: Concurrent Double-Booking Race Condition
- **Problem:** Two patients click "Book" on Dr. A's `11:15` slot at the exact same millisecond. Application-level `if slotAvailable` checks both pass and double-book the doctor.
- **Solution:** Enforce exclusivity inside PostgreSQL with a **partial unique index**:
  ```sql
  CREATE UNIQUE INDEX uniq_doctor_active_slot
  ON appointments (doctor_id, slot_start)
  WHERE status IN ('BOOKED', 'CHECKED_IN', 'IN_VITALS', 'READY_FOR_DOCTOR', 'IN_CONSULTATION');
  ```
  `sqlerr` maps `23505` to `409 Conflict` with the next available slot. Cancelled/no-show rows are excluded so freed slots become bookable immediately.

### Challenge 2: Negative Pharmacy Stock & Expired Batch Dispensing
- **Problem:** Two pharmacists dispense the last 5 strips of Amoxicillin at once, or a batch expires between prescription creation and dispensing.
- **Solution:** Execute dispensing in a single PostgreSQL transaction:
  ```sql
  SELECT id, quantity, expiry_date
  FROM medicine_batches
  WHERE medicine_id = $1 AND quantity > 0 AND expiry_date > CURRENT_DATE
  ORDER BY expiry_date ASC   -- FEFO (First Expired, First Out)
  FOR UPDATE;
  ```
  Combined with a table-level `CHECK (quantity >= 0)` constraint, concurrent transactions serialize safely per medicine batch and insufficient stock rolls back cleanly with `409 Conflict`.

### Challenge 3: Duplicate Requests on Retries / Double-Clicks
- **Problem:** Flaky mobile networks or impatient double-clicks cause duplicate `POST /appointments` or double `POST /pharmacy/dispense` deductions.
- **Solution:** Implement `middleware/idempotency.go` requiring an `Idempotency-Key` header on mutating booking/dispense endpoints. Store `(key, actor_id, request_hash, status_code, response_body)` in Redis/Postgres with TTL so retries replay the exact original response safely.

### Challenge 4: Rigid Slot Collapse from Late Arrivals & Walk-Ins
- **Problem:** Fixed 10-minute slots + 5-minute breaks collapse as soon as one patient arrives 20 minutes late or walk-ins arrive.
- **Solution:** Decouple **capacity reservation** (`slot_start`/`slot_end`) from **live consultation order** (daily queue token allocated atomically via `doctor_daily_counters` at check-in). Late arrivals within the grace window receive `LATE` and queue behind already checked-in patients without rewriting other rows.

### Challenge 5: Stale Scheduled Emails (24h Reminder After Cancellation/Reschedule)
- **Problem:** An Asynq reminder job scheduled 24 hours before `slot_start` still fires after a patient or doctor cancels/reschedules.
- **Solution:** Embed `{appointment_id, expected_version, expected_slot_start}` in the job payload. When the worker wakes up, it queries Postgres first; if status is not `BOOKED` or `version`/`slot_start` changed, the worker drops the task cleanly (`return nil`).

### Challenge 6: Immediate Access Revocation for Deactivated Staff
- **Problem:** A departing doctor's Clerk JWT remains valid for minutes after the Admin deactivates them.
- **Solution:** On every authenticated request, `middleware/auth.go` checks `users.status = 'ACTIVE'` (backed by Postgres or a short-TTL Redis key invalidated immediately on deactivation). Historical rows (`consultations`, `prescriptions`, `audit_logs`) stay untouched and attributed forever.

### Challenge 7: Nurse Least-Privilege Privacy Boundary
- **Problem:** Even if the UI hides history tabs, a nurse shouldn't be able to hit an API endpoint and read past diagnoses or prescriptions.
- **Solution:** Defense-in-depth: RBAC middleware rejects `NURSE` on `/patients/:id/history` with `403 Forbidden`, **and** triage endpoints serialize a dedicated `TriagePatientDTO` containing only identity, allergies, and current visit vitals.

### Challenge 8: Timezone Accuracy for Slots & Daily Queue Counters
- **Problem:** Server running in UTC computes tomorrow's queue token date incorrectly for `Asia/Kolkata` mornings (`00:00–05:30 IST`).
- **Solution:** Store all event timestamps as UTC `TIMESTAMPTZ`, and compute `queue_date` / shift windows explicitly using `time.LoadLocation(cfg.HospitalTimezone)`.

### Challenge 9: Horizontal SSE Broadcasting
- **Problem:** In-memory Go channels lose live queue updates when a second backend instance is added.
- **Solution:** Publish queue events to **Redis Pub/Sub**; every Go instance subscribes and fans out to its connected SSE clients (with heartbeat pings and clean disconnect handling via `r.Context().Done()`).

### Challenge 10: Walk-In to Clerk Account Linking
- **Problem:** A walk-in registered by a receptionist later self-registers on Clerk, risking duplicate patient profiles and split history.
- **Solution:** Keep `patients.clerk_user_id` nullable & unique. On Clerk `user.created` webhook, match verified email/phone against unlinked walk-in rows and atomically attach `clerk_user_id` (or flag for receptionist merge if ambiguous).

---

## 6. Verification & Testing Strategy

### 6.1 Unit Tests (`go test ./...`)
- Appointment state-machine transitions (valid & invalid jumps, terminal immutability).
- Hybrid slot calculator (shift duration + buffer + walk-in capacity + `Asia/Kolkata` boundary cases).
- FEFO batch allocation logic (multiple batches, expired batch skipped, partial dispensing).
- RBAC permission matrix table-driven tests across all 6 roles.

### 6.2 Integration Tests (`testcontainers-go` + Real PostgreSQL & Redis)
- Spin up ephemeral PostgreSQL 16 + Redis containers per test suite, run all `tern` migrations.
- **Concurrency tests (executed with `go test -race ./...`):**
  1. **Double-booking test:** 50 goroutines simultaneously book the exact same `(doctor_id, slot_start)` → assert **exactly 1** returns `201`, **49** return `409 Conflict`.
  2. **Concurrent dispensing test:** 20 goroutines simultaneously dispense `3` units each from a medicine with `10` total units across 2 batches → assert total dispensed `<= 10`, remaining stock `>= 0`, FEFO order respected.
  3. **Concurrent check-in token test:** 30 goroutines check in patients for the same doctor & day → assert unique sequential tokens `1..30` with zero gaps/duplicates.
- **Privacy & security tests:**
  - Verify `NURSE` gets `403 Forbidden` on `/patients/:id/history` and no history fields appear in `/triage/queue`.
  - Verify `DEACTIVATED` staff gets `401/403` even with a syntactically valid Clerk JWT.
  - Verify `PATIENT A` gets `403/404` on `PATIENT B`'s appointments and prescriptions.
- **Worker tests:**
  - Verify cancelled/rescheduled appointment drops stale 24h reminder job cleanly.
  - Verify idempotency key replays exact response on duplicate `POST /appointments` and `POST /pharmacy/dispense`.

### 6.3 Load Testing (`k6`)
- Target key read/write paths (slot availability lookup, concurrent appointment booking spike, live queue snapshot, pharmacy dispensing).
- Record `p50`, `p95`, `p99` latency, throughput (req/s), and error rates (`0` unexpected 5xx) in the repository `README.md`.

### 6.4 Build & Lint Gates
- `sqlc generate` produces zero diff against committed generated code.
- `go vet ./...`, `golangci-lint run`, and `go test -race ./...` pass cleanly before merging each milestone.
