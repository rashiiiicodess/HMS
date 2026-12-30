# Product Requirements Document (PRD) — Hospital Management System (HMS)

**Repository:** `github.com/rashiiiicodess/HMS`  
**Version:** 1.0 (OPD-Only MVP)  
**Status:** Ready for Architecture & Implementation  
**Tech Stack:** Go (Echo v4), PostgreSQL (`pgx/v5`, `tern`), Redis + Asynq, Clerk Auth, Resend, Zerolog, New Relic, OpenAPI, Testcontainers

---

## 1. Overview & Goals

**HMS** is a production-grade backend for a single hospital's **Outpatient Department (OPD)**. It manages the complete patient journey: registration, department-based appointment booking, check-in queue tokens, triage vitals, doctor consultations, digital prescriptions, batch-tracked pharmacy inventory, email notifications, and immutable audit logging.

### Goals
1. **Correctness under concurrency:** Prevent double-booked doctor slots, duplicate queue tokens, and negative pharmacy stock using database-level guarantees.
2. **Real-world OPD resilience:** Separate slot capacity from actual consultation order so late arrivals and walk-ins never break the schedule.
3. **Strict clinical privacy:** Enforce least-privilege RBAC (e.g., nurses record vitals without access to past medical history or past prescriptions).
4. **Accountability & traceability:** Keep an append-only audit log and never delete departing staff records so patient charts remain legally and historically intact.
5. **Reliable async workflows:** Deliver booking confirmations, 24-hour reminders, cancellation notices, and post-visit prescriptions reliably via Redis + Asynq + Resend.

---

## 2. Core Engineering Challenges & Edge Cases

| # | Challenge / Edge Case | Engineering Solution |
| :- | :--- | :--- |
| 1 | **Two patients book the same slot simultaneously** | PostgreSQL **partial unique index** on `(doctor_id, slot_start)` for active statuses (`BOOKED`, `CHECKED_IN`, `IN_VITALS`, `READY_FOR_DOCTOR`, `IN_CONSULTATION`). Duplicate insert raises SQLSTATE `23505` → API returns `409 Conflict` with next available slot. |
| 2 | **Two pharmacists dispense the last stock simultaneously** | Dispensing runs inside a DB transaction using `SELECT ... FROM medicine_batches ... FOR UPDATE` (ordered by `expiry_date ASC` for **FEFO**) plus `CHECK (quantity >= 0)`. Insufficient stock rolls back cleanly with `409 Conflict`. |
| 3 | **Double-click / network retry duplicate requests** | `Idempotency-Key` header support on `POST /appointments` and `POST /pharmacy/dispense`, preventing duplicate bookings or double stock deductions. |
| 4 | **Slot drift from late arrivals & walk-ins** | Hybrid **Capacity Slot + Dynamic Check-In Queue Token** model with a configurable late grace window (`15 min`) and per-doctor walk-in buffer. |
| 5 | **Doctor cancels an appointment (or takes emergency leave)** | Dedicated cancellation flow (see Section 6.4): updates status to `CANCELLED_BY_DOCTOR`, logs audit entry, releases the slot, cancels any pending 24h reminder job, and immediately enqueues a cancellation email with rebooking options. |
| 6 | **Stale 24-hour reminder emails** | Scheduled reminder jobs carry `appointment_id` + `scheduled_version`. Before sending, the worker re-queries Postgres; if the appointment is cancelled, rescheduled, or already checked in, the job exits silently. |
| 7 | **Batch expires between prescription and dispensing** | Transaction re-checks `expiry_date > CURRENT_DATE` before deducting stock; expired batches are blocked even if the UI showed them earlier. |
| 8 | **Duplicate daily queue tokens under concurrent check-ins** | Atomic token allocation using `doctor_daily_counters` row locking + unique constraint on `(doctor_id, queue_date, token_number)`. |
| 9 | **Walk-in patient later self-registers via Clerk** | Nullable unique `patients.clerk_user_id`. Verified email/phone match links the existing walk-in record cleanly without duplicating patient history. |
| 10 | **Concurrent edits on vitals or patient profile** | Optimistic locking via `version` column (`UPDATE ... WHERE id = $1 AND version = $2`), returning `409 Conflict` if stale. |
| 11 | **Timezone boundary bugs on schedules & daily tokens** | Store all timestamps in UTC (`TIMESTAMPTZ`), compute shift slots and daily queue dates in the hospital's configured IANA timezone (e.g., `Asia/Kolkata`). |

---

## 3. Roles & Permissions

Every account has **exactly one role**. Permissions are enforced server-side via Clerk JWT verification + RBAC middleware + resource ownership checks.

| Permission / Action | Admin | Receptionist | Nurse | Doctor | Pharmacist | Patient |
| :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| Bootstrap / manage staff accounts & invites | Yes | No | No | No | No | No |
| Deactivate / reactivate staff | Yes | No | No | No | No | No |
| Create / update departments | Yes | No | No | No | No | No |
| Configure doctor schedules & slot rules | Yes | No | No | No | No | No |
| View hospital-wide stats & queue count per doctor | Yes | Live queue | Waiting queue | Own queue | Pharmacy alerts | No |
| View append-only audit logs | Yes | No | No | No | No | No |
| Register walk-in patient | Yes | Yes | No | No | No | Self only |
| Browse departments, doctors & available slots | Yes | Yes | Read | Read | No | Yes |
| Book / reschedule appointment | Yes | Yes (any) | No | No | No | Yes (own) |
| Cancel appointment | Yes | Yes (any) | No | Yes (own)* | No | Yes (own) |
| Check in patient & assign daily queue token | Yes | Yes | No | No | No | No |
| Record / update current visit vitals | No | No | Yes | Read | No | Read (own) |
| View past medical history & past prescriptions | Audit only | No | **No** | Yes (assigned) | Queue only | Read (own) |
| Record consultation notes, diagnosis & prescription | No | No | No | Yes (own) | No | No |
| Mark consultation as completed | No | No | No | Yes (own) | No | No |
| Manage medicine catalog & batch stock | Read / Alerts | No | No | Stock badge | Yes | No |
| Dispense medicine (full / partial) | No | No | No | No | Yes | No |

*\*Doctors may cancel their own upcoming appointments (e.g., emergency/unavailable); Admin may cancel single appointments or an entire schedule range.*

---

## 4. Accounts & Organization

### 4.1 First Admin Bootstrap
- On first startup (or via a one-time CLI/seed task), the system provisions the **initial Admin account** from environment configuration (`HMS_ADMIN_EMAIL`, etc.) linked to a Clerk user.
- There is no public endpoint to create an Admin account.

### 4.2 One Role Per Account & Staff Invites
- Each user account has **strictly one role**: `ADMIN`, `RECEPTIONIST`, `NURSE`, `DOCTOR`, `PHARMACIST`, or `PATIENT`.
- Admin creates all staff accounts via an **invite flow**: Admin enters staff details + role (and department for doctors) → backend creates an `INVITED` user record and triggers a Clerk invitation email → once accepted, status becomes `ACTIVE`.
- Public Clerk signups are **always** assigned the `PATIENT` role by default and can never self-assign a staff role.

### 4.3 Patient Registration & Walk-In Accounts
- **Self-registration:** Patients sign up directly through Clerk; backend creates/syncs a `patients` record.
- **Walk-in registration:** Receptionist registers a walk-in immediately without forcing Clerk signup (`clerk_user_id` is nullable). If that patient later signs up via Clerk with a matching verified email/phone, the accounts are linked safely (or flagged for receptionist confirmation) so visit history stays unified.

### 4.4 Staff Deactivation (Never Delete)
- Departing staff accounts are **deactivated (`status = 'DEACTIVATED'`, `deactivated_at` set)** — **never hard-deleted** from the database.
- **Access revocation:** A deactivated user immediately loses all API and login access (enforced on every request by checking `users.status = 'ACTIVE'`, not just JWT expiry).
- **Historical integrity:** A deactivated doctor's authored consultations, diagnoses, prescriptions, and vitals (for nurses) remain permanently intact and properly attributed inside patient charts and audit logs.
- **Future appointments handling:** When a doctor is deactivated, the Admin must resolve their remaining upcoming `BOOKED` appointments (bulk cancel with patient notification emails, or reassign).

---

## 5. Departments

- **Admin manages departments** (create, rename, update description, activate/deactivate). Examples: General Medicine, Cardiology, Pediatrics, Orthopedics, Dermatology.
- **Strict 1-to-1 assignment for doctors:** Each doctor belongs to **exactly one department** (`doctor_profiles.department_id NOT NULL REFERENCES departments(id)`).
- **Booking flow filtering:** Both the **Receptionist** and **Patient** narrow doctors and available slots by department when booking an appointment.
- **Deactivation rule:** A department with active doctors cannot be deleted or deactivated until those doctors are reassigned or deactivated.

---

## 6. Appointments

### 6.1 Two-Way Booking & Hybrid Slot Model
- **Two-way booking:** Both **Patients** (for themselves) and **Receptionists** (for any patient, including walk-ins) can book appointments.
- **Capacity Slots:** Admin configures each doctor's shift (e.g., `11:00–17:00`, `10 min` slot duration, `5 min` buffer, optional walk-in buffer capacity).
- **Dynamic Queue Order:** Actual consultation order is driven by the **daily queue token** (`doctor_id + queue_date`) issued at **check-in**, preventing schedule collapse when one patient runs late.
- **Double-Booking Prevention:** Enforced by the PostgreSQL partial unique index on `(doctor_id, slot_start)` for active statuses.

### 6.2 Appointment Lifecycle (Lifetime)

```mermaid
stateDiagram-v2
    [*] --> BOOKED: Patient or Receptionist books slot
    [*] --> CHECKED_IN: Walk-in registered & checked in
    BOOKED --> CANCELLED_BY_PATIENT: Patient / Receptionist cancels
    BOOKED --> CANCELLED_BY_DOCTOR: Doctor / Admin cancels
    BOOKED --> NO_SHOW: Grace window passed / EOD cleanup
    BOOKED --> CHECKED_IN: Arrives on time & token issued
    BOOKED --> LATE: Arrives within grace window
    LATE --> CHECKED_IN: Queued behind waiting patients
    CHECKED_IN --> IN_VITALS: Nurse starts triage
    IN_VITALS --> READY_FOR_DOCTOR: Nurse saves vitals
    READY_FOR_DOCTOR --> IN_CONSULTATION: Doctor starts consultation
    IN_CONSULTATION --> COMPLETED: Doctor finishes & saves prescription
    CANCELLED_BY_PATIENT --> [*]
    CANCELLED_BY_DOCTOR --> [*]
    NO_SHOW --> [*]
    COMPLETED --> [*]
```

- **Late-arrival grace window** (default `15 min`): arriving inside the window marks `LATE` and appends the patient behind already-checked-in patients; missing the window marks `NO_SHOW` and frees capacity for walk-ins.
- **Terminal states** (`COMPLETED`, `CANCELLED_BY_PATIENT`, `CANCELLED_BY_DOCTOR`, `NO_SHOW`) are final and cannot transition back to active states.
- **Real-time updates:** Status transitions publish events to **Redis Pub/Sub**, pushed live to dashboards via **SSE**.

### 6.3 Doctor Cancelling an Appointment (Single or Bulk Emergency Leave)
When a **Doctor** cancels their own upcoming `BOOKED` appointment—or **Admin** cancels an entire day/shift due to emergency leave:
1. **Allowed states:** Only `BOOKED` (or `CHECKED_IN` if the patient hasn't started consultation yet, requiring a clear `cancellation_reason`). Completed consultations can never be cancelled.
2. **State & slot release:** Transactionally sets `status = 'CANCELLED_BY_DOCTOR'`, saves `cancellation_reason`, `cancelled_by`, and `cancelled_at`. Because the partial unique index excludes cancelled statuses, the slot is freed immediately (or blocked via a `doctor_leaves` entry if the doctor is unavailable).
3. **Notification:** Immediately enqueues an async **Doctor Cancellation Email** via Asynq/Resend explaining the cancellation, reason (safe public message), and instructions to rebook another slot or contact reception.
4. **Reminder cancellation:** Any previously scheduled **24-hour reminder** becomes a no-op automatically because the worker checks the live appointment status before sending.
5. **Audit trail:** Writes an `APPOINTMENT_CANCELLED_BY_DOCTOR` record to `audit_logs`.
6. **Already checked-in patients:** Receptionist sees the alert live via SSE so they can re-assign the patient to another doctor in the same department if needed.

---

## 7. Medical Records, Vitals & Prescriptions

### 7.1 Vitals (Nurse)
- Nurse views checked-in patients awaiting triage and records/updates:
  - Systolic/diastolic BP, pulse rate, body temperature, SpO2, respiratory rate, height, weight, and short triage notes.
- Once saved, nurse transitions appointment to `READY_FOR_DOCTOR`.
- **Strict privacy boundary:** Nurse endpoints return **only** `TriagePatientDTO` (name, age/gender, allergies, current visit vitals). Past diagnoses, past consultation notes, and past prescriptions are **never** returned.

### 7.2 Consultations & Past Records (Doctor)
- Doctor reviews current vitals alongside full patient history, allergies, and prior prescriptions.
- Records symptoms, clinical notes, diagnosis, and optional follow-up date.
- Marking the consultation `COMPLETED` **locks** the record and prescription from silent overwrites. Any later correction requires an audited **addendum** entry.

### 7.3 Digital Prescriptions
- Doctor picks medicines from the pharmacy catalog with **dosage, frequency, duration, prescribed quantity, and instructions**.
- Shows an informational **live stock badge** so the doctor knows availability without being blocked from prescribing out-of-stock medicines.
- Upon completion:
  1. The prescription becomes visible in the Pharmacist's queue.
  2. The **post-visit prescription email** job is enqueued for the patient (see Section 9).

### 7.4 Pharmacy & Batch-Tracked Inventory
- **Per-batch tracking:** Every restock creates a `medicine_batches` row (`batch_number`, `expiry_date`, `quantity`, `received_at`).
- **FEFO & expiry protection:** Dispensing automatically selects the earliest-expiring active batch (`expiry_date > CURRENT_DATE`) and blocks expired batches.
- **Decoupled fulfillment:** Appearing in the pharmacy queue is **optional**—patients may purchase medicines from an outside pharmacy. Stock is decremented **only** when the pharmacist records a hospital fulfillment (supports **partial** or **full** dispensing; otherwise status stays `PENDING` or is marked `FULFILLED_EXTERNALLY`).
- **Alerts:** Each medicine has a `reorder_level`. Pharmacist and Admin dashboards display low-stock (`active_qty <= reorder_level`) and expiring-soon (within `30 days`) alerts.

---

## 8. Notifications & Reminders

All emails are sent **asynchronously** via **Redis + Asynq + Resend** with exponential backoff retries (never blocking HTTP API responses). Every notification checks current DB state immediately before sending.

| Trigger Event | Recipient | Email Content | Timing |
| :--- | :--- | :--- | :--- |
| **Appointment booked** (self-booked or receptionist-booked with email) | Patient | Booking confirmation: doctor, department, date/time, cancellation policy | Immediate (async) |
| **24-hour reminder** | Patient | *"Your appointment with Dr. X is in 24 hours"* + slot & hospital info | Scheduled `slot_start - 24h` *(skipped if booked < 24h ahead or cancelled/rescheduled)* |
| **Appointment rescheduled** | Patient | Updated date/time + cancels old reminder and schedules new 24h reminder | Immediate (async) |
| **Appointment cancelled by doctor / admin** | Patient | Cancellation notice, reason, and prompt to rebook / call reception | Immediate (async) |
| **Consultation completed / prescription created** | Patient | Post-visit summary & **prescription details** (medicines, dosage, frequency, duration, instructions, follow-up date) | Immediate after `COMPLETED` |
| **Staff invited** | Staff | Onboarding invitation link (via Clerk) | Immediate |
| **Low-stock & expiring-batch digest** | Pharmacist & Admin | Summary of medicines below `reorder_level` or expiring within 30 days | Scheduled daily |

- **Additional background job:** End-of-day `NO_SHOW` cleanup marks remaining un-arrived `BOOKED` appointments from the day as `NO_SHOW`.
- **Walk-ins without email:** If a walk-in patient has no email address on file, email jobs are gracefully skipped (logged at `INFO` level, never treated as an error).

---

## 9. Security, Audit & Threat Model

### 9.1 Security Controls & Audit Logging
- **Authentication:** Clerk JWT signature & expiry verified on every protected request; backend also verifies `users.status = 'ACTIVE'` in DB/cache so deactivated staff lose access instantly.
- **Authorization:** Strict RBAC middleware + ownership checks (patients only see their own records; doctors only complete their own appointments).
- **Append-only `audit_logs` table:** Records `actor_id`, `actor_role`, `action`, `resource_type`, `resource_id`, `metadata` (JSONB), `ip_address`, `request_id`, and `created_at`. No `UPDATE`/`DELETE` endpoints exist for audit logs.
  - Audited events include: viewing past medical history, creating/updating vitals, completing consultations, creating/dispensing prescriptions, restocking batches, staff invites/deactivations, and appointment cancellations.

### 9.2 Threat Model Summary

| Threat | Risk | Mitigation |
| :--- | :--- | :--- |
| **Privilege escalation** (patient claiming doctor/admin role) | Critical | Server-side role lookup from `users` table; public signup hardcoded to `PATIENT`; no client-supplied role accepted. |
| **IDOR** (Patient A reading Patient B's prescriptions) | Critical | Every patient endpoint scopes SQL queries with `WHERE patient_id = $authenticated_patient_id`. |
| **Unauthorized medical history snooping by Nurse** | High | RBAC blocks history endpoints (`403 Forbidden`) + separate `TriagePatientDTO` omits historical clinical fields. |
| **Deactivated staff retaining access via old JWT** | High | Active-status check enforced on every request (backed by DB/short-TTL Redis cache). |
| **Race conditions** (double booking / negative stock) | High | Partial unique index on appointments; `SELECT ... FOR UPDATE` + `CHECK (quantity >= 0)` on batches. |
| **Tampered audit trail** | Medium | Append-only table with no mutation APIs; restricted DB privileges in production. |
| **API abuse / brute force** | Medium | Per-IP / per-user rate limiting (middleware already in boilerplate), request validation, parameterized SQL only. |

---

## 10. Out of Scope (v1)

- Billing, payments, invoicing, refunds, and insurance workflows.
- IPD features (beds, wards, inpatient admissions, shift nursing charts, discharge summaries).
- Multi-hospital / multi-branch tenancy.
- Laboratory, radiology, or diagnostic test ordering.
- SMS / WhatsApp / push notifications (email only via Resend).
- Automated AI / agentic features.

---

## 11. Assumptions & Open Items

### Assumptions
- Single physical hospital operating in one configured IANA timezone (default: `Asia/Kolkata`).
- All hospital staff have valid email addresses for Clerk invitations and operational alerts.
- Prescription emails are informational digital copies; hospital pharmacy dispensing remains optional.
- Every active medicine batch has a valid `expiry_date` and non-negative integer `quantity`.
- PostgreSQL 16+ and Redis are available in local (Docker) and production environments.

### Open Items (To Confirm Before Coding)
1. **Default reminder/grace configs:** Confirm default late-arrival grace window (`15 min`) and expiring-batch warning threshold (`30 days`) — stored as configurable env/settings values.
2. **Doctor self-cancellation cutoff:** Can a doctor cancel an appointment right up to the start time, or only up to X hours before (with Admin override allowed anytime)?
3. **Consultation addendum flow:** Confirm whether a simple text addendum table attached to `consultations` is sufficient for post-completion corrections in v1.
4. **Prescription PDF vs HTML email:** Decide whether the post-visit prescription email uses formatted HTML only (fast, simple in v1) or also attaches a generated PDF.
5. **Walk-in email requirement:** Confirm whether patient email is optional for walk-in registration (currently assumed optional; phone required).

---

## 12. Implementation Milestones

1. **Milestone 1 — Foundation:** `tern` SQL migrations, Clerk + RBAC middleware, active-status enforcement, Admin bootstrap, Departments, Staff invite/deactivation, Patient registration & walk-ins.
2. **Milestone 2 — Appointments & Live Queue:** Doctor schedules, hybrid slot booking (partial unique index + idempotency keys), check-in tokens (`doctor_daily_counters`), late grace window, doctor cancellation flow, SSE + Redis Pub/Sub live queue.
3. **Milestone 3 — Clinical Flow:** Nurse vitals (`TriagePatientDTO` + optimistic locking), Doctor consultations, prescription creation with stock badge, post-completion immutability.
4. **Milestone 4 — Pharmacy & Inventory:** Medicine catalog, batch restocking, FEFO dispensing (`SELECT ... FOR UPDATE`), decoupled external fulfillment, low-stock & expiry alerts.
5. **Milestone 5 — Notifications, Audit & Verification:** Asynq email jobs (booking, 24h reminder, cancellation, post-visit prescription, daily stock digest, EOD `NO_SHOW` cleanup), append-only `audit_logs`, `testcontainers-go` concurrency tests (`go test -race`), and `k6` load benchmarks.
