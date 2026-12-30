# Technical Implementation Plan — Hospital Management System (HMS)

**Repository:** `github.com/rashiiiicodess/HMS`  
**PRD Reference:** [PRD.md](./PRD.md)  
**Stack:** Go 1.24+ · Echo v4 · PostgreSQL 16 (`pgx/v5`, `sqlc`, `tern`, `btree_gist`) · Redis + Asynq · Clerk Auth · Resend · Zerolog · New Relic · OpenAPI · Testcontainers · k6

---

## 1. Goal Description

Translate the HMS OPD v1 PRD into a **production-grade, modular Go backend** built on top of the existing `apps/backend` architecture. The implementation prioritizes:
- Strict separation of concerns across HTTP transport, business logic, type-safe SQL (`sqlc`), and async background workers (`outbox` relay + `asynq`).
- Database-level correctness guarantees (zero overlapping doctor bookings, zero leave/booking collisions, zero double-dispensing or negative stock, atomic queue tokens, immutable audit logs).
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
    │       └── main.go                # Entry point: config, DB, Redis, server, outbox relay, workers, graceful shutdown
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
    │   │   │   ├── outbox.sql         # transactional outbox events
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
    │   ├── outbox/                    # Transactional outbox relay worker (Postgres -> Asynq / Redis Pub/Sub)
    │   ├── lib/
    │   │   ├── email/                 # Resend client & HTML templates
    │   │   ├── job/                   # Asynq server, task definitions, handlers, scheduler
    │   │   └── utils/                 # Timezone, pagination cursor, hashing helpers
    │   ├── errs/ & sqlerr/            # Typed HTTP errors & pgx error mapping (23505/23P01/23514 -> 409)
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
    Repo --> PG[("PostgreSQL 16\n(Domain + outbox_events)")]
    PG --> Relay["Outbox Relay Worker\n(FOR UPDATE SKIP LOCKED)"]
    Relay --> Events["Redis Pub/Sub\n(internal/events)"]
    Events --> SSE["SSE Stream\n(/api/v1/stream/queue)"]
    Relay --> Queue["Asynq Producer\n(internal/lib/job)"]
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
   - Writes domain changes, `audit_logs`, and **`outbox_events` rows inside the exact same DB transaction** so no email or queue event is ever lost on crash.

3. **Database Queries (`repository/` + `database/queries/` + `database/sqlc/`):**
   - All SQL queries live in `.sql` files and are compiled into type-safe Go code via **`sqlc`** using `pgx/v5` (zero runtime ORM magic, compile-time query safety).
   - `sqlerr` translates PostgreSQL errors cleanly:
     - `23505` (unique violation) → `409 Conflict`
     - `23P01` (exclusion violation — overlapping slot) → `409 Conflict`
     - `23514` (check violation — e.g. negative stock / over-dispensing) → `409 Conflict`
   - Schema changes are strictly managed via versioned `tern` migrations.

4. **Transactional Outbox Relay & Async Workers (`internal/outbox/` + `internal/lib/job/`):**
   - A **basic Outbox Relay** is built in **Milestone 1** so events are continuously drained from day one (no stale backlog). It polls `outbox_events` where `status = 'PENDING'` using `SELECT ... FOR UPDATE SKIP LOCKED`, dispatches each event to **Asynq** using `asynq.TaskID(event.ID.String())` (deduplicating relay retries) or **Redis Pub/Sub**, and marks it `PUBLISHED`.
   - **Asynq** workers backed by Redis process non-blocking side effects and scheduled jobs:
     - `email:appointment_booked` (immediate)
     - `email:appointment_reminder_24h` (scheduled at `slot_start - 24h`)
     - `email:appointment_rescheduled` (immediate)
     - `email:appointment_cancelled` (immediate, with doctor reason)
     - `email:prescription_ready` (immediate after consultation `COMPLETED` — notice only, no medical details or PDF)
     - `pharmacy:low_stock_digest` (cron: daily)
     - `appointments:eod_no_show_cleanup` (cron: end of clinic day in hospital timezone)
   - Every email worker passes `outbox_event_id` to **Resend as the `Idempotency-Key` header**, preventing duplicate emails even if a worker crashes after sending but before acknowledging completion.
   - Configured with exponential backoff retries, timeouts, and dead-letter visibility.

---

## 4. Appointment Statuses & Allowed State Transitions

Every appointment moves through a strictly validated state machine enforced inside `service/appointment.go` (and mirrored in `model/appointment.go`).

| Status | Occupies Slot? | Triggered By | Allowed Next Statuses | Description |
| :--- | :---: | :--- | :--- | :--- |
| `BOOKED` | **Yes** | `PATIENT`, `RECEPTIONIST`, `ADMIN` | `CHECKED_IN`, `LATE`, `CANCELLED_BY_PATIENT`, `CANCELLED_BY_DOCTOR`, `NO_SHOW` | Initial state when a scheduled slot is reserved. |
| `LATE` | **Yes** | `RECEPTIONIST`, `ADMIN` | `IN_VITALS`, `CANCELLED_BY_DOCTOR`, `NO_SHOW` | Patient arrived within grace window (e.g., `15 min`); receives queue token placed behind waiting on-time patients. |
| `CHECKED_IN` | **Yes** | `RECEPTIONIST`, `ADMIN` | `IN_VITALS`, `CANCELLED_BY_DOCTOR` | On-time arrival or walk-in registered and assigned daily queue token. |
| `IN_VITALS` | **Yes** | `NURSE` | `READY_FOR_DOCTOR`, `CANCELLED_BY_DOCTOR` | Nurse opened triage via `POST /appointments/:id/start-vitals`. |
| `READY_FOR_DOCTOR` | **Yes** | `NURSE` | `IN_CONSULTATION`, `CANCELLED_BY_DOCTOR` | Vitals recorded; patient is ready for doctor consultation. |
| `IN_CONSULTATION` | **Yes** | `DOCTOR` | `COMPLETED` | Doctor actively consulting patient. |
| `COMPLETED` | **Yes** | `DOCTOR` | *(Terminal)* | Visit finished early or on time; slot stays occupied so it cannot be re-booked. |
| `CANCELLED_BY_PATIENT` | No | `PATIENT`, `RECEPTIONIST`, `ADMIN` | *(Terminal)* | Slot freed immediately for booking. |
| `CANCELLED_BY_DOCTOR` | No | `DOCTOR`, `ADMIN` | *(Terminal)* | Doctor/admin cancelled with reason; slot freed (or blocked by leave) & email queued via outbox. |
| `NO_SHOW` | No | System (EOD job), `RECEPTIONIST`, `ADMIN` | *(Terminal)* | Patient missed grace window; slot freed for walk-ins/reporting. |

> **Important:** Keeping `COMPLETED` and `LATE` in the occupied-slot list ensures finishing a consultation early never frees that historical time block for a new overlapping booking.

---

## 5. API Endpoint Specification

Base path: `/api/v1` · Auth: `Authorization: Bearer <clerk_jwt>` (except `/healthz`, `/readyz`, `/webhooks/clerk`).

### 5.1 Authentication & Onboarding
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `POST` | `/webhooks/clerk` | Signed Clerk webhook | Syncs user creation (`PATIENT` default or accepting staff invite) & account linking |
| `GET` | `/auth/me` | Any active user | Returns authenticated user profile, role, and department/patient summary |

### 5.2 Admin & Staff Governance
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `POST` | `/admin/staff/invites` | `ADMIN` | Invite staff (`DOCTOR`, `NURSE`, `RECEPTIONIST`, `PHARMACIST`); sets `INVITED` status + sends Clerk invite |
| `GET` | `/admin/staff` | `ADMIN` | List staff with filters (`role`, `department_id`, `status`) & cursor pagination |
| `PATCH` | `/admin/staff/:id` | `ADMIN` | Update staff metadata / doctor department |
| `POST` | `/admin/staff/:id/deactivate` | `ADMIN` | Soft-deactivate staff (`DEACTIVATED`), revoke access immediately; preserves all history |
| `POST` | `/admin/staff/:id/reactivate` | `ADMIN` | Reactivate previously deactivated staff account |
| `GET` | `/admin/dashboard/stats` | `ADMIN` | Hospital-wide counts, appointment breakdown, live queue count **per doctor**, pharmacy alert summary |
| `GET` | `/admin/audit-logs` | `ADMIN` | Filterable, cursor-paginated read-only audit trail (`actor_id`, `action`, `resource_type`, date range) |

### 5.3 Departments
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `GET` | `/departments` | Any active user | List active departments (used for narrowing doctors during booking) |
| `POST` | `/admin/departments` | `ADMIN` | Create department |
| `PATCH` | `/admin/departments/:id` | `ADMIN` | Rename / update / deactivate department (blocked if active doctors remain) |

### 5.4 Doctor Schedules & Availability
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `GET` | `/doctors` | Any active user | List doctors (filterable by `department_id`, active only) |
| `POST` | `/admin/doctors/:id/schedules` | `ADMIN` | Lock doctor row (`FOR UPDATE`), configure shift window (`start_time`, `end_time`, `slot_duration_min`, `buffer_min`, `walk_in_buffer`) |
| `PATCH` | `/admin/doctors/:id/schedules/:scheduleId` | `ADMIN` | Lock the doctor row, and reject the change if future bookings fall outside the new hours. Booking also verifies the slot is in the future and within the schedule. |
| `POST` | `/admin/doctors/:id/leaves` | `ADMIN` | Lock doctor row (`FOR UPDATE`). Cancel affected `BOOKED` appointments. If any patient is `LATE`, `CHECKED_IN` or `IN_VITALS`, reject the leave until reception resolves them (cancel and rebook in v1). |
| `GET` | `/doctors/:id/availability?date=YYYY-MM-DD` | Any active user | Returns computed capacity slots (free/booked/blocked) in hospital timezone |

### 5.5 Patient Registration & Demographics
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `POST` | `/patients/walk-in` | `ADMIN`, `RECEPTIONIST` | Create walk-in patient record immediately (`clerk_user_id` nullable; phone required, email optional) |
| `GET` | `/patients` | `ADMIN`, `RECEPTIONIST` | Search patients by phone, email, name, or patient code (cursor paginated) |
| `GET` | `/patients/me` | `PATIENT` | View own profile, allergies, and visit summary |
| `PATCH` | `/patients/me` | `PATIENT` | Update own contact/emergency details & allergies (optimistic lock `version`) |
| `PATCH` | `/patients/:id` | `ADMIN`, `RECEPTIONIST` | Update patient demographics (optimistic lock `version`) |
| `GET` | `/patients/:id/history` | `DOCTOR` (assigned only) | Full past visits, diagnoses & prescriptions **only if doctor has a current or completed visit with this patient** (`status IN ('CHECKED_IN','LATE','IN_VITALS','READY_FOR_DOCTOR','IN_CONSULTATION','COMPLETED')` — excludes cancelled/no-show bookings; `403` for unrelated doctors, `NURSE`, and `ADMIN`); audited read |
| `GET` | `/patients/me/history` | `PATIENT` | Read-only view of own vitals, diagnoses, visits & prescriptions |

> **Clinical History Access Policy:** `ADMIN` does **not** have routine access to raw patient medical history (`GET /patients/:id/history` returns `403 Forbidden`). Admins monitor operational stats and `audit_logs` only, enforcing least-privilege healthcare privacy. Any future break-glass compliance access must be implemented as a separate, explicitly justified, heavily audited endpoint.

### 5.6 Appointment Lifecycle
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `POST` | `/appointments` | `PATIENT`, `RECEPTIONIST`, `ADMIN` | Book slot (**requires `Idempotency-Key`**); patients up to **7 days ahead**; walk-in buffer slots **reception-only**; locks doctor row, checks future/shift/leave, inserts appointment + outbox events |
| `GET` | `/appointments` | Role-scoped | List appointments (`PATIENT`: own; `DOCTOR`: own; `RECEPTIONIST`/`ADMIN`: all with filters) |
| `GET` | `/appointments/:id` | Role-scoped | Fetch single appointment detail (ownership checked) |
| `POST` | `/appointments/:id/reschedule` | `PATIENT` (own, ≥1h before slot), `RECEPTIONIST`, `ADMIN` | Locks doctor row, checks future/schedule/leave, atomically moves slot; writes reschedule outbox event & invalidates old 24h reminder |
| `POST` | `/appointments/:id/check-in` | `RECEPTIONIST`, `ADMIN` | Check in patient (`CHECKED_IN` or `LATE` based on **15-min** grace window), atomically assigns daily queue token, writes SSE outbox event |
| `POST` | `/appointments/:id/cancel` | `PATIENT` (own, ≥1h before slot), `RECEPTIONIST`, `ADMIN` | Cancel appointment (`CANCELLED_BY_PATIENT`); frees slot & writes SSE outbox event |
| `POST` | `/appointments/:id/doctor-cancel` | `DOCTOR` (own, before consultation), `ADMIN` | Cancel from `BOOKED`/`LATE`/`CHECKED_IN`/`IN_VITALS`/`READY_FOR_DOCTOR` with required `cancellation_reason` (`CANCELLED_BY_DOCTOR`), frees slot, writes cancellation email + SSE outbox events |
| `GET` | `/queue/live` | `ADMIN`, `RECEPTIONIST`, `NURSE`, `DOCTOR` | Snapshot of today's live OPD queue per doctor |
| `GET` | `/stream/queue` | `ADMIN`, `RECEPTIONIST`, `NURSE`, `DOCTOR` | **SSE stream** of real-time queue & status events from Redis Pub/Sub (no replay; client must re-fetch `GET /queue/live` on every connect/reconnect) |

### 5.7 Clinical — Vitals, Consultations & Prescriptions
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `GET` | `/triage/queue` | `NURSE` | Returns `TriagePatientDTO[]` (no past history) for `CHECKED_IN`, `LATE`, and `IN_VITALS` patients |
| `POST` | `/appointments/:id/start-vitals` | `NURSE` | Transitions `CHECKED_IN` or `LATE` → `IN_VITALS` & broadcasts SSE outbox event |
| `PUT` | `/appointments/:id/vitals` | `NURSE` | Create/update current visit vitals (allowed while `IN_VITALS`, optimistic lock `version`); audited write |
| `POST` | `/appointments/:id/ready-for-doctor` | `NURSE` | Transitions `IN_VITALS` → `READY_FOR_DOCTOR` (requires vitals recorded) & broadcasts SSE outbox event |
| `POST` | `/appointments/:id/start-consultation` | `DOCTOR` (own) | Transitions `READY_FOR_DOCTOR` → `IN_CONSULTATION` |
| `POST` | `/appointments/:id/complete` | `DOCTOR` (own) | Saves consultation notes, symptoms, diagnosis, follow-up & digital prescription in one DB transaction; locks record, moves to `COMPLETED`, & writes post-visit Rx email outbox event |
| `POST` | `/consultations/:id/addendums` | `DOCTOR` (author) | Append immutable plain-text correction/note after consultation completion (audited) |

### 5.8 Pharmacy & Batch Inventory
| Method | Endpoint | Access | Purpose |
| :--- | :--- | :--- | :--- |
| `GET` | `/pharmacy/medicines` | `PHARMACIST`, `DOCTOR`, `ADMIN` | Search catalog with aggregated active (non-expired) stock badge |
| `POST` | `/pharmacy/medicines` | `PHARMACIST`, `ADMIN` | Add medicine master entry (name, generic, form, strength, unit, `reorder_level`) |
| `PATCH` | `/pharmacy/medicines/:id` | `PHARMACIST`, `ADMIN` | Update medicine metadata / `reorder_level` |
| `POST` | `/pharmacy/medicines/:id/batches` | `PHARMACIST`, `ADMIN` | Restock as a new batch (`batch_number`, `expiry_date`, `quantity`) |
| `GET` | `/pharmacy/alerts` | `PHARMACIST`, `ADMIN` | Low-stock medicines (`<= reorder_level`) & batches expiring within 30 days |
| `GET` | `/pharmacy/prescriptions` | `PHARMACIST` | Prescription queue (`PENDING`, `PARTIALLY_DISPENSED`, `DISPENSED`, `FULFILLED_EXTERNALLY`) |
| `POST` | `/pharmacy/prescriptions/:id/dispense` | `PHARMACIST` | Full/partial FEFO dispensing (**requires `Idempotency-Key`**; locks prescription → items → batches) |
| `POST` | `/pharmacy/prescriptions/:id/mark-external` | `PHARMACIST` | Marks prescription `FULFILLED_EXTERNALLY` (locks prescription; no stock deducted) |

---

## 6. Core Technical Challenges & Engineering Solutions

### Challenge 1: Overlapping Bookings (Not Just Identical Start Times)
- **Problem:** A unique index on `(doctor_id, slot_start)` still allows `11:00–11:15` and `11:10–11:25` to overlap for the same doctor if slot durations change. Also, omitting `COMPLETED` allows early-finished visits to free up their historical time slot.
- **Solution:** Enforce range non-overlap inside PostgreSQL using `btree_gist` and an **exclusion constraint**:
  ```sql
  CREATE EXTENSION IF NOT EXISTS btree_gist;

  ALTER TABLE appointments
  ADD CONSTRAINT no_overlapping_doctor_slots
  EXCLUDE USING gist (
    doctor_id WITH =,
    tstzrange(slot_start, slot_end, '[)') WITH &&
  )
  WHERE (status IN (
    'BOOKED', 'LATE', 'CHECKED_IN', 'IN_VITALS',
    'READY_FOR_DOCTOR', 'IN_CONSULTATION', 'COMPLETED'
  ));
  ```
  `sqlerr` maps SQLSTATE `23P01` (`exclusion_violation`) to `409 Conflict` with the next available slot. Only `CANCELLED_BY_PATIENT`, `CANCELLED_BY_DOCTOR`, and `NO_SHOW` release the time range.

### Challenge 2: Lost or Duplicate Emails After DB Commit (Transactional Outbox + End-to-End Idempotency)
- **Problem:** If the Go server crashes (or Redis briefly drops) between PostgreSQL `COMMIT` and calling Asynq, emails are lost. Conversely, if the relay/worker crashes *after* sending an email or enqueueing a task but before marking it done, retries can send **duplicate** emails.
- **Solution:** Implement the **Transactional Outbox Pattern** (with the basic relay built in **Milestone 1**, not deferred to Milestone 4):
  - `outbox_events` table (`id` UUID, `event_type`, `payload` JSONB, `status` [`PENDING`/`PUBLISHED`/`FAILED`], `attempts`, `available_at`, `created_at`, `published_at`).
  - Inside the **exact same Postgres transaction** as the business write, insert the corresponding `outbox_events` row.
  - The **Outbox Relay Worker** (`internal/outbox`) polls `PENDING` rows with `FOR UPDATE SKIP LOCKED`, enqueues to **Asynq** using **`asynq.TaskID(event.ID.String())`** (deduplicating relay retries), or publishes to **Redis Pub/Sub**, and marks the row `PUBLISHED`.
  - Every email worker passes `outbox_event_id` to **Resend as the `Idempotency-Key` header**, guaranteeing no duplicate email is sent even if the worker crashes after Resend accepts the request.

### Challenge 3: Leave, Schedule Edits & Booking Collisions
- **Problem:** A patient books `14:00–14:15` while an Admin adds leave (`13:00–16:00`) or shrinks the shift window (`11:00–13:00`), or a booking lands in the past / outside shift hours.
- **Solution:** **Serialize booking, reschedule, schedule edits, and leave creation on the doctor's row** inside their PostgreSQL transactions:
  ```sql
  SELECT user_id FROM doctor_profiles WHERE user_id = $1 FOR UPDATE;
  ```
  - **Booking / Reschedule:** Locks doctor row → validates `slot_start > NOW()`, slot falls inside an active `doctor_schedules` shift (in hospital timezone), and no overlapping `doctor_leaves` row exists → inserts/updates appointment.
  - **Schedule Edit (`PATCH /schedules/:scheduleId`):** Locks doctor row → checks whether any active future appointments fall outside the new shift hours; if so, **rejects with `409 Conflict`** returning the affected appointment IDs so Admin handles them explicitly before shrinking hours.
  - **Add Leave (including same-day leave):** Locks doctor row → cancel affected `BOOKED` appointments. If any patient is `LATE`, `CHECKED_IN` or `IN_VITALS`, return them to reception for reassignment or cancellation before the leave is saved. `IN_CONSULTATION` visits are left untouched so the doctor finishes the active consultation.

### Challenge 4: Double Dispensing, Negative Stock & Lock-Order Deadlocks
- **Problem:** Two different pharmacists using **different `Idempotency-Key`s** dispense the same prescription simultaneously—or two prescriptions listing the same medicines in opposite order (`[A, B]` vs `[B, A]`) lock batches in opposite order and **deadlock**.
- **Solution:** Enforce strict **global lock ordering** inside a single PostgreSQL transaction:
  1. Lock the prescription row: `SELECT id, status FROM prescriptions WHERE id = $1 FOR UPDATE;`
     - Reject with `409 Conflict` if `status IN ('DISPENSED', 'FULFILLED_EXTERNALLY')`.
  2. Lock prescription items `ORDER BY medicine_id, id`, and batches `ORDER BY expiry_date, id`:
     ```sql
     SELECT id, medicine_id, prescribed_qty, dispensed_qty
     FROM prescription_items
     WHERE prescription_id = $1
     ORDER BY medicine_id ASC, id ASC
     FOR UPDATE;
     ```
     - Verify `dispensed_qty + requested_qty <= prescribed_qty` (backed by DB `CHECK (dispensed_qty <= prescribed_qty)`).
  3. Lock active non-expired batches sorted deterministically by **`expiry_date ASC, id ASC`** (FEFO + deadlock-free tie-breaker):
     ```sql
     SELECT id, quantity, expiry_date
     FROM medicine_batches
     WHERE medicine_id = $1 AND quantity > 0 AND expiry_date > CURRENT_DATE
     ORDER BY expiry_date ASC, id ASC
     FOR UPDATE;
     ```
     - Deduct quantities (backed by DB `CHECK (quantity >= 0)`).
  4. Insert `dispense_records`, update `dispensed_qty`, update prescription status (`PARTIALLY_DISPENSED` or `DISPENSED`), and write `audit_logs`.
  Sorting items by `medicine_id ASC, id ASC` and batches by `expiry_date ASC, id ASC` guarantees a single global lock order across all concurrent transactions.

### Challenge 5: Duplicate Requests on Retries / Double-Clicks
- **Problem:** Flaky networks or double-clicks trigger duplicate `POST /appointments` or duplicate `POST /pharmacy/dispense` calls.
- **Solution:** `middleware/idempotency.go` requires an `Idempotency-Key` header on booking and dispensing endpoints. Stores `(key, actor_id, request_hash, status_code, response_body)` in Redis/Postgres with TTL so retries replay the exact original response safely.

### Challenge 6: Rigid Slot Collapse from Late Arrivals & Walk-Ins
- **Problem:** Fixed 10-minute slots + 5-minute breaks collapse when one patient arrives late or walk-ins show up.
- **Solution:** Decouple **capacity reservation** (`slot_start`/`slot_end`) from **live consultation order** (daily queue token allocated atomically via `doctor_daily_counters` at check-in). Late arrivals within the grace window receive `LATE` and queue behind waiting on-time patients without shifting other rows.

### Challenge 7: Stale Scheduled Emails (24h Reminder After Cancellation/Reschedule)
- **Problem:** An Asynq reminder job scheduled 24 hours before `slot_start` still fires after a patient or doctor cancels/reschedules.
- **Solution:** Embed `{appointment_id, expected_version, expected_slot_start}` in the job payload. When the worker runs, it checks Postgres first; if status is not `BOOKED` or `version`/`slot_start` changed, the worker exits cleanly (`return nil`).

### Challenge 8: Immediate Access Revocation for Deactivated Staff
- **Problem:** A departing doctor's Clerk JWT remains valid briefly after Admin deactivation.
- **Solution:** Every protected request checks `users.status = 'ACTIVE'` (backed by Postgres or a short-TTL Redis cache key invalidated immediately on deactivation). Authored clinical records and audit logs remain permanently intact.

### Challenge 9: Strict Clinical Privacy (`NURSE`, `ADMIN`, Unrelated `DOCTOR`)
- **Problem:** Over-broad endpoints expose patient history to nurses, admins, or doctors who aren't treating that patient (or had only a cancelled/no-show booking).
- **Solution:** Defense-in-depth:
  - `GET /patients/:id/history` allows `DOCTOR` **only when a current or completed visit links `doctor_id` and `patient_id`** (`status IN ('CHECKED_IN','LATE','IN_VITALS','READY_FOR_DOCTOR','IN_CONSULTATION','COMPLETED')` — excludes `BOOKED` future-only, `CANCELLED_*`, and `NO_SHOW`; `403` otherwise, and `403` for `NURSE` and `ADMIN`).
  - `GET /triage/queue` serializes a dedicated `TriagePatientDTO` that never includes past diagnoses, notes, or prescriptions.

### Challenge 10: Missed SSE Live Updates on Reconnect
- **Problem:** Redis Pub/Sub is fire-and-forget and does not replay messages missed during a network drop or tab sleep.
- **Solution:** Follow the **snapshot-then-stream** pattern: whenever a client connects or reconnects to `GET /stream/queue`, it immediately reloads `GET /queue/live` to reconcile state before consuming incremental SSE events.

### Challenge 11: Timezone Accuracy & Walk-In Clerk Linking
- **Timezone:** Store all timestamps as UTC `TIMESTAMPTZ`; compute shift slots and `queue_date` using `time.LoadLocation(cfg.HospitalTimezone)` (e.g., `Asia/Kolkata`).
- **Walk-in linking:** `patients.clerk_user_id` is nullable & unique. **Never auto-link by phone number alone** (families often share numbers). On Clerk `user.created`, auto-link only on a verified email match; otherwise flag for explicit receptionist confirmation.

---

## 7. Implementation Milestones (Scoped Order)

| Milestone | Scope | Exit Criteria |
| :--- | :--- | :--- |
| **Milestone 1: Auth, Schedules, Booking & Basic Outbox Relay** | `tern` migrations (`btree_gist`, `outbox_events`, `users`, `departments`, `doctor_profiles`, `doctor_schedules`, `doctor_leaves`, `patients`, `appointments`, `doctor_daily_counters`), `sqlc.yaml`, Clerk + RBAC + active-status check, Admin staff/departments, Doctor schedules/leaves (with row lock & arrived-patient check before saving leave), Walk-in & self-booking (future/shift/leave checks, **exclusion constraint**, idempotency keys), check-in tokens, doctor cancellation. Basic outbox relay with `FOR UPDATE SKIP LOCKED`, so events are delivered from the first release. | Overlapping booking, schedule-edit conflict, and leave-vs-booking concurrency tests pass under `go test -race`; outbox events drain cleanly without piling up. |
| **Milestone 2: Clinical Records** | `vitals`, `consultations`, `consultation_addendums`, `prescriptions`, `prescription_items`. Nurse `TriagePatientDTO`, `start-vitals`, optimistic-locked vitals, `ready-for-doctor`, Doctor current/completed-visit-only history check, consultation completion (locks record & writes Rx outbox event). | Nurse `403`, unrelated/cancelled-only doctor `403`, and `ADMIN` `403` history privacy tests pass. |
| **Milestone 3: Pharmacy & Batch Inventory** | `medicines`, `medicine_batches`, `dispense_records`. Catalog CRUD, batch restocking, `expiry_date` & `reorder_level` alerts, decoupled `mark-external`, **locked prescription → items (`medicine_id, id`) → FEFO batches (`expiry_date, id`) dispensing**. | Parallel different-idempotency-key double-dispensing & opposite-order deadlock tests pass (`stock >= 0`, `dispensed_qty <= prescribed_qty`). |
| **Milestone 4: Emails, Live Updates & Hardening** | Full Asynq email handlers with Resend `Idempotency-Key` (`outbox_event_id`) — booking, 24h reminder, reschedule, doctor cancel, post-visit Rx, daily low-stock digest, EOD `NO_SHOW` cleanup — Redis Pub/Sub + **SSE live queue** (with reconnect `/queue/live` reload), `audit_logs` query API, full Testcontainers `-race` suite, `k6` load testing. | Stale-reminder, duplicate-email retry, and outbox-crash tests pass; `k6` `p50`/`p95`/`p99` benchmarks documented in `README.md`. |

---

## 8. Verification & Testing Strategy

### 8.1 Unit Tests (`go test ./...`)
- Appointment state-machine table-driven tests (every valid/invalid transition including `LATE`, `IN_VITALS`, `COMPLETED`, `NO_SHOW`).
- Hybrid slot calculator (shift duration + buffer + walk-in capacity + `Asia/Kolkata` boundary cases).
- FEFO batch allocation logic (expired batch skipped, partial dispensing).
- RBAC permission matrix across all 6 roles.

### 8.2 Integration & Concurrency Tests (`testcontainers-go`, `go test -race ./...`)
Spin up ephemeral PostgreSQL 16 (with `btree_gist`) + Redis containers and run all `tern` migrations:
1. **Overlapping booking test:** 50 goroutines book overlapping ranges (`11:00–11:15`, `11:10–11:25`) for the same doctor → **exactly 1** succeeds (`201`), **49** return `409 Conflict`.
2. **Completed slot preservation test:** Mark an appointment `COMPLETED` early → attempting to book an overlapping range returns `409 Conflict`.
3. **Leave vs. booking collision test:** Run concurrent `POST /appointments` and `POST /admin/doctors/:id/leaves` on the same doctor & time window → assert zero active `BOOKED` appointments overlap the created leave.
4. **Double-dispensing test (different idempotency keys):** Two pharmacists concurrently request the full remaining quantity of the same prescription → **exactly 1** succeeds, the other gets `409 Conflict`, `dispensed_qty <= prescribed_qty`, and batch `quantity >= 0`.
5. **Concurrent check-in token test:** 30 goroutines check in patients for the same doctor & day → unique sequential tokens `1..30`.
6. **Privacy & revocation tests:** `NURSE`, `ADMIN`, and unrelated `DOCTOR` all get `403` on `/patients/:id/history`; `DEACTIVATED` staff gets `401/403` with a valid Clerk JWT.
7. **Outbox & stale-reminder tests:** Verify outbox row is rolled back if booking transaction fails; verify cancelled/rescheduled appointment drops stale 24h reminder cleanly.

### 8.3 Load Testing (`k6`) & Build Gates
- Load test slot availability, booking spike, live queue snapshot, and pharmacy dispensing; record `p50`/`p95`/`p99` latency, req/s, and error rates in `README.md`.
- Gates before each milestone merge: `sqlc generate` produces zero diff, `go vet ./...`, `golangci-lint run`, and `go test -race ./...` pass.
