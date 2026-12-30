# Product Requirements Document (PRD) — Hospital Management System (HMS)

**Repository:** `github.com/rashiiiicodess/HMS`  
**Version:** 1.0 (OPD-Only MVP)  
**Status:** Locked — Ready for Milestone 1 Implementation  
**Tech Stack:** Go (Echo v4), PostgreSQL 16 (`pgx/v5`, `sqlc`, `tern`, `btree_gist`), Redis + Asynq, Clerk Auth, Resend, Zerolog, New Relic, OpenAPI, Testcontainers, k6

---

## 1. Overview & Goals

**HMS** is a production-grade backend for a single hospital's **Outpatient Department (OPD)**. It manages the complete patient journey: registration, department-based appointment booking, check-in queue tokens, triage vitals, doctor consultations, digital prescriptions, batch-tracked pharmacy inventory, email notifications, and immutable audit logging.

### Goals
1. **Correctness under concurrency:** Prevent overlapping doctor bookings, leave/schedule collisions, duplicate queue tokens, double dispensing, and negative pharmacy stock using database-level guarantees.
2. **Real-world OPD resilience:** Separate slot capacity from actual consultation order so late arrivals and walk-ins never break the schedule.
3. **Strict clinical privacy:** Enforce least-privilege RBAC (e.g., nurses record vitals without access to past medical history; admins get no routine clinical history; doctors only see patients with a current or completed visit with them).
4. **Accountability & traceability:** Keep an append-only audit log and never delete departing staff records so patient charts remain legally and historically intact.
5. **Reliable async workflows:** Use a **transactional outbox** + Redis/Asynq + Resend so booking confirmations, 24-hour reminders, cancellation notices, and "prescription ready" emails are never lost or duplicated.

---

## 2. Core Engineering Challenges & Edge Cases

| # | Challenge / Edge Case | Engineering Solution |
| :- | :--- | :--- |
| 1 | **Overlapping bookings for the same doctor** (e.g., `11:00–11:15` and `11:10–11:25`) | PostgreSQL **exclusion constraint** (`btree_gist`) on `(doctor_id WITH =, tstzrange(slot_start, slot_end, '[)') WITH &&)` covering `BOOKED`, `LATE`, `CHECKED_IN`, `IN_VITALS`, `READY_FOR_DOCTOR`, `IN_CONSULTATION`, and `COMPLETED`. SQLSTATE `23P01` → `409 Conflict`. |
| 2 | **Two pharmacists dispense the last stock / double-dispense** | Strict global lock order inside a DB transaction: `prescriptions` (`FOR UPDATE`) → `prescription_items` (`ORDER BY medicine_id, id FOR UPDATE`) → `medicine_batches` (`ORDER BY expiry_date, id FOR UPDATE`, FEFO) + `CHECK (dispensed_qty <= prescribed_qty)` + `CHECK (quantity >= 0)`. |
| 3 | **Double-click / network retry duplicate requests** | `Idempotency-Key` header support on `POST /appointments` and `POST /pharmacy/dispense`, preventing duplicate bookings or double stock deductions. |
| 4 | **Slot drift from late arrivals & walk-ins** | Hybrid **Capacity Slot + Dynamic Check-In Queue Token** model, `15-minute` late grace window, and dedicated **walk-in buffer slots** reserved exclusively for reception. |
| 5 | **Schedule edits & same-day leave colliding with bookings** | Lock doctor row (`SELECT user_id FROM doctor_profiles WHERE user_id = $1 FOR UPDATE`) on booking, reschedule, shift edit, and leave creation. Reject shift changes that strand future bookings; reject same-day leave while patients are `LATE`/`CHECKED_IN`/`IN_VITALS` until reception resolves them (**cancel and rebook** in v1). |
| 6 | **Lost or duplicate emails after DB commit** | **Transactional Outbox** (`outbox_events` written in the same Postgres transaction) + basic outbox relay (`FOR UPDATE SKIP LOCKED`, `asynq.TaskID(event.ID)`) starting in Milestone 1, plus Resend `Idempotency-Key` (`outbox_event_id`). |
| 7 | **Stale 24-hour reminder emails** | Scheduled reminder jobs carry `{appointment_id, expected_version, expected_slot_start}`. Worker re-queries Postgres before sending; if cancelled, rescheduled, or already checked in, the job exits silently. |
| 8 | **Batch expires between prescription and dispensing** | Transaction re-checks `expiry_date > CURRENT_DATE` before deducting stock; expired batches are blocked even if shown earlier. |
| 9 | **Duplicate daily queue tokens under concurrent check-ins** | Atomic token allocation using `doctor_daily_counters` row locking + unique constraint on `(doctor_id, queue_date, token_number)`. |
| 10 | **Walk-in patient later self-registers via Clerk** | Nullable unique `patients.clerk_user_id`. **Never auto-link by phone number alone** (families often share phone numbers). Auto-link only on verified email match; otherwise flag for explicit receptionist confirmation. |
| 11 | **Concurrent edits on vitals or patient profile** | Optimistic locking via `version` column (`UPDATE ... WHERE id = $1 AND version = $2`), returning `409 Conflict` if stale. |
| 12 | **Timezone boundary bugs on schedules & daily tokens** | Store all timestamps in UTC (`TIMESTAMPTZ`), compute shift slots and daily queue dates in the hospital's configured IANA timezone (default: `Asia/Kolkata`). |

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
| Book / reschedule appointment | Yes | Yes (any + walk-in buffer) | No | No | No | Yes (own, up to 7d ahead, ≥1h cutoff) |
| Cancel appointment | Yes | Yes (any) | No | Yes (own, before consultation) | No | Yes (own, ≥1h before slot) |
| Check in patient & assign daily queue token | Yes | Yes | No | No | No | No |
| Start triage & record/update current visit vitals | No | No | Yes | Read | No | Read (own) |
| View past medical history & past prescriptions | **No** | No | **No** | Yes (current/completed visit only) | Queue only | Read (own) |
| Record consultation notes, diagnosis & prescription | No | No | No | Yes (own) | No | No |
| Mark consultation as completed | No | No | No | Yes (own) | No | No |
| Manage medicine catalog & batch stock | Read / Alerts | No | No | Stock badge | Yes | No |
| Dispense medicine (full / partial) | No | No | No | No | Yes | No |

> **History access rule:** Admins get **no** access to patient clinical history (`403 Forbidden`). Doctors get access **only** for patients with a current or completed visit with them (`CHECKED_IN`, `LATE`, `IN_VITALS`, `READY_FOR_DOCTOR`, `IN_CONSULTATION`, `COMPLETED`).

---

## 4. Accounts & Organization

### 4.1 First Admin Bootstrap
- On first startup (or via a one-time seed task), the system provisions the **initial Admin account** from environment configuration (`HMS_ADMIN_EMAIL`, etc.) linked to a Clerk user.
- There is no public endpoint to create an Admin account.

### 4.2 One Role Per Account & Staff Invites
- Each user account has **strictly one role**: `ADMIN`, `RECEPTIONIST`, `NURSE`, `DOCTOR`, `PHARMACIST`, or `PATIENT`.
- Admin creates all staff accounts via an **invite flow**: enters staff details + role (and department for doctors) → backend creates an `INVITED` record and sends a Clerk invite → once accepted, status becomes `ACTIVE`.
- Public Clerk signups are **always** assigned `PATIENT` and can never self-assign a staff role.

### 4.3 Patient Registration & Walk-In Accounts
- **Self-registration:** Patients sign up directly through Clerk; backend creates/syncs a `patients` record.
- **Walk-in registration:** Receptionist creates a walk-in patient record immediately (**phone number required; email optional**). `clerk_user_id` is nullable until later linked.
- **Account linking rule:** **Never link walk-in records automatically by phone number alone** (families often share numbers). Auto-link only when a verified Clerk email matches an unlinked walk-in record; otherwise require explicit receptionist confirmation.

### 4.4 Staff Deactivation (Never Delete)
- Departing staff accounts are **deactivated (`status = 'DEACTIVATED'`, `deactivated_at` set)** — **never hard-deleted**.
- **Immediate revocation:** Deactivated users lose all API and login access on the very next request (`users.status = 'ACTIVE'` checked server-side on every call, not just JWT expiry).
- **Historical integrity:** Authored consultations, diagnoses, prescriptions, and vitals remain permanently intact and attributed inside patient charts and audit logs.
- **Future bookings:** When a doctor is deactivated, Admin resolves remaining upcoming `BOOKED` appointments via cancel-and-rebook with patient notification emails.

---

## 5. Departments

- **Admin manages departments** (create, rename, update description, activate/deactivate).
- **Strict 1-to-1 assignment:** Each doctor belongs to **exactly one department** (`doctor_profiles.department_id NOT NULL REFERENCES departments(id)`).
- **Booking flow filtering:** Both Receptionist and Patient narrow doctors and available slots by department when booking.
- **Deactivation rule:** A department with active doctors cannot be deleted or deactivated until those doctors are reassigned or deactivated.

---

## 6. Appointments

### 6.1 Two-Way Booking, Booking Limits & Hybrid Slot Model
- **Two-way booking:** Both **Patients** (for themselves) and **Receptionists** (for any patient, including walk-ins) can book appointments.
- **Patient booking limits:**
  - Patients can book up to **7 days ahead**.
  - Patients can **cancel or reschedule up to 1 hour before** `slot_start`.
- **Walk-in buffer slots:** Because the PostgreSQL exclusion constraint forbids overlapping slots for the same doctor, a "walk-in buffer" **cannot** double up on a booked slot. It is defined as **dedicated time slots reserved exclusively for receptionists** to book walk-in patients.
- **Dynamic queue order:** Consultation order is driven by the **daily queue token** (`doctor_id + queue_date`) issued at **check-in**, preventing schedule collapse when one patient arrives late.
- **Overlapping booking prevention:** Enforced by PostgreSQL **`btree_gist` exclusion constraint** on `(doctor_id WITH =, tstzrange(slot_start, slot_end, '[)') WITH &&)` covering `BOOKED`, `LATE`, `CHECKED_IN`, `IN_VITALS`, `READY_FOR_DOCTOR`, `IN_CONSULTATION`, and `COMPLETED`.

### 6.2 Appointment Lifecycle (Lifetime)

```mermaid
stateDiagram-v2
    [*] --> BOOKED: Patient or Receptionist books slot
    [*] --> CHECKED_IN: Walk-in registered & checked in
    BOOKED --> CANCELLED_BY_PATIENT: Patient / Receptionist cancels
    BOOKED --> CANCELLED_BY_DOCTOR: Doctor / Admin cancels
    BOOKED --> NO_SHOW: Grace window passed / EOD cleanup
    BOOKED --> CHECKED_IN: Arrives on time & token issued
    BOOKED --> LATE: Arrives within 15-min grace window
    LATE --> IN_VITALS: Nurse starts triage
    LATE --> CANCELLED_BY_DOCTOR: Doctor / Admin cancels
    LATE --> NO_SHOW: Fails to proceed / EOD cleanup
    CHECKED_IN --> IN_VITALS: Nurse starts triage
    CHECKED_IN --> CANCELLED_BY_DOCTOR: Doctor / Admin cancels
    IN_VITALS --> READY_FOR_DOCTOR: Nurse saves vitals
    IN_VITALS --> CANCELLED_BY_DOCTOR: Doctor / Admin cancels
    READY_FOR_DOCTOR --> IN_CONSULTATION: Doctor starts consultation
    READY_FOR_DOCTOR --> CANCELLED_BY_DOCTOR: Doctor / Admin cancels
    IN_CONSULTATION --> COMPLETED: Doctor finishes & saves prescription
    CANCELLED_BY_PATIENT --> [*]
    CANCELLED_BY_DOCTOR --> [*]
    NO_SHOW --> [*]
    COMPLETED --> [*]
```

- **Late-arrival grace window:** **15 minutes** after `slot_start`. Arriving inside the window marks `LATE` and queues the patient behind already-checked-in patients; missing it marks `NO_SHOW` and frees the slot.
- **Doctor cancellation:** Allowed **any time before consultation** (`BOOKED`, `LATE`, `CHECKED_IN`, `IN_VITALS`, `READY_FOR_DOCTOR`), with a required `cancellation_reason`.
- **Completed visits keep their slot:** `COMPLETED` remains inside the exclusion constraint so finishing early never frees a historical time block for re-booking.

### 6.3 Doctor Cancellation, Schedule Changes & Reassignment (v1)
- **Single appointment cancellation:** Doctor/Admin provides `cancellation_reason` → sets `CANCELLED_BY_DOCTOR`, frees the slot, writes an outbox event for the cancellation email (and SSE alert), and records `audit_logs`.
- **Schedule changes:** Editing a doctor's shift locks the doctor row and **rejects the change (`409 Conflict`) if future active bookings fall outside the new hours**.
- **Same-day leave:** Locks the doctor row. Cancels affected `BOOKED` appointments (with cancellation emails via outbox). **Rejects same-day leave if any patients are currently `LATE`, `CHECKED_IN`, or `IN_VITALS`** until reception resolves them.
- **Reassignment (v1):** There is no automatic doctor-to-doctor reassignment API in v1. Reassigning a patient is handled as **"cancel and rebook"** with another available doctor in the same department.

---

## 7. Medical Records, Vitals & Prescriptions

### 7.1 Vitals (Nurse)
- Nurse starts triage (`CHECKED_IN` / `LATE` → `IN_VITALS`), records/updates current visit vitals (BP, pulse, temperature, SpO2, respiratory rate, height, weight, triage notes), and moves the patient to `READY_FOR_DOCTOR`.
- **Strict privacy boundary:** Nurse endpoints return **only** `TriagePatientDTO` (basic identity, allergies, current visit vitals). Past diagnoses, notes, and prescriptions are never returned.

### 7.2 Consultations, Past Records & Addendums (Doctor)
- Doctor accesses full patient history **only** for patients with a current or completed visit with them (excluding future-only `BOOKED`, `CANCELLED_*`, and `NO_SHOW`).
- Records symptoms, clinical notes, diagnosis, and optional follow-up date.
- Marking the consultation `COMPLETED` **locks** the record and prescription from silent overwrites. Post-completion corrections are appended as immutable **plain-text addendums** (audited).

### 7.3 Digital Prescriptions
- Doctor picks medicines from the pharmacy catalog with dosage, frequency, duration, prescribed quantity, and instructions (sees an informational stock badge; not blocked if out of stock).
- Upon completion:
  1. Prescription appears in the Pharmacist's queue.
  2. An outbox event triggers a **"prescription is ready" email** to the patient (no medical details and no PDF attached — directs them to log in to view securely).

### 7.4 Pharmacy & Batch-Tracked Inventory
- **Per-batch tracking:** Every restock creates a `medicine_batches` row (`batch_number`, `expiry_date`, `quantity`, `received_at`).
- **FEFO & expiry protection:** Automatically selects earliest-expiring active batch (`expiry_date > CURRENT_DATE, id ASC`) and blocks expired batches.
- **Decoupled fulfillment:** Hospital pharmacy purchase is **optional** — patients may buy externally (`PENDING` or marked `FULFILLED_EXTERNALLY`). Supports full or partial dispensing.
- **Concurrency safety:** Strict lock order `prescriptions` → `prescription_items` (`ORDER BY medicine_id, id`) → `medicine_batches` (`ORDER BY expiry_date, id`) + `CHECK (dispensed_qty <= prescribed_qty)` + `CHECK (quantity >= 0)`.
- **Alerts:** `reorder_level` low-stock warnings and **30-day** expiring-batch alerts on Pharmacist and Admin dashboards.

---

## 8. Notifications & Reminders (Transactional Outbox)

All notifications are written to **`outbox_events` in the same PostgreSQL transaction** as the business change, drained by the **outbox relay** (`FOR UPDATE SKIP LOCKED`, `asynq.TaskID(event.ID)`) starting in **Milestone 1**, and sent via **Resend** using `outbox_event_id` as the `Idempotency-Key` header.

| Trigger Event | Recipient | Email Content | Timing |
| :--- | :--- | :--- | :--- |
| **Appointment booked** | Patient | Confirmation: doctor, department, date/time, cancellation policy | Immediate (async via outbox) |
| **24-hour reminder** | Patient | *"Your appointment with Dr. X is in 24 hours"* + slot & hospital info | Scheduled `slot_start - 24h` *(skipped if <24h away or cancelled/rescheduled)* |
| **Appointment rescheduled** | Patient | Updated date/time (invalidates prior 24h reminder) | Immediate (async via outbox) |
| **Appointment cancelled by doctor / admin** | Patient | Cancellation notice, reason, and prompt to rebook | Immediate (async via outbox) |
| **Consultation completed / prescription created** | Patient | **Notice only: *"Your prescription is ready"*** with link to view securely in the portal (**no medical details, no PDF**) | Immediate after `COMPLETED` |
| **Staff invited** | Staff | Onboarding invitation link (via Clerk) | Immediate |
| **Low-stock & expiring-batch digest** | Pharmacist & Admin | Medicines at/below `reorder_level` or expiring within **30 days** | Scheduled daily |

- **Additional cron job:** End-of-day `NO_SHOW` cleanup marks remaining un-arrived `BOOKED` / `LATE` appointments as `NO_SHOW`.
- **Walk-ins without email:** Email jobs are gracefully skipped and logged.

---

## 9. Security, Audit & Threat Model

### 9.1 Security Controls & Audit Logging
- **Authentication:** Clerk JWT verified on every protected request, plus `users.status = 'ACTIVE'` check so deactivated staff lose access immediately.
- **Authorization:** Strict RBAC middleware + ownership checks (patients own records only; doctors current/completed visits only; nurses & admins blocked from `/patients/:id/history`).
- **Append-only `audit_logs` table:** Records `actor_id`, `actor_role`, `action`, `resource_type`, `resource_id`, `metadata` (JSONB), `ip_address`, `request_id`, `created_at`. No `UPDATE`/`DELETE` endpoints exist.

### 9.2 Threat Model Summary

| Threat | Risk | Mitigation |
| :--- | :--- | :--- |
| **Privilege escalation** (patient claiming staff/admin role) | Critical | Server-side role lookup from `users`; public signup hardcoded to `PATIENT`. |
| **IDOR** (Patient A reading Patient B's records) | Critical | All patient queries scoped to `WHERE patient_id = $authenticated_patient_id`. |
| **Unauthorized clinical history access** (Nurse, Admin, unrelated Doctor) | High | RBAC returns `403` for `NURSE`/`ADMIN`; doctors restricted to current/completed visits; `TriagePatientDTO` omits historical fields. |
| **Deactivated staff retaining access via old JWT** | High | Server-side active-status check enforced on every request. |
| **Overlapping bookings / double dispensing / negative stock** | High | `btree_gist` exclusion constraint (incl. `LATE`, `COMPLETED`); global lock ordering (`prescriptions` → `items(medicine_id, id)` → `batches(expiry_date, id)`) + `CHECK` constraints. |
| **Cross-family walk-in account hijacking** | High | Never auto-link walk-in accounts by phone number alone; verified email match or explicit receptionist confirmation only. |
| **PHI leakage via email** | Medium | Prescription emails contain **no medical details and no PDF** — only a portal login notice. |
| **Tampered audit trail** | Medium | Append-only table with no mutation APIs; restricted DB privileges in production. |

---

## 10. Out of Scope (v1)

- Billing, payments, invoicing, refunds, and insurance workflows.
- IPD features (beds, wards, inpatient admissions, discharge summaries).
- Multi-hospital / multi-branch tenancy.
- Automatic doctor-to-doctor appointment reassignment API (handled via **cancel and rebook** in v1).
- Laboratory, radiology, or diagnostic test ordering.
- SMS / WhatsApp / push notifications (email only via Resend).
- PDF attachment generation for prescriptions.
- Automated AI / agentic features.

---

## 11. Locked Configuration Defaults & Assumptions

- **Hospital timezone:** Single configured IANA timezone (default: `Asia/Kolkata`).
- **Late-arrival grace window:** `15 minutes` (configurable via env/settings).
- **Expiring-batch warning threshold:** `30 days` (configurable via env/settings).
- **Patient booking window:** Up to **7 days ahead**.
- **Patient cancel/reschedule cutoff:** Up to **1 hour before** `slot_start`.
- **Doctor cancellation cutoff:** Any time **before consultation begins**, with a required reason.
- **Consultation addendums:** Plain text, append-only, immutable.
- **Walk-in registration:** Phone number required; email optional.
- **Prescription email format:** Notification only (*"your prescription is ready"* — no medical details, no PDF).

---

## 12. Implementation Milestones

Matches [TECHNICAL_PLAN.md](./TECHNICAL_PLAN.md):

1. **Milestone 1 — Auth, Schedules, Booking & Basic Outbox Relay:** `tern` migrations (`btree_gist`, `outbox_events`, core tables), `sqlc.yaml`, Clerk + RBAC + active-status check, Admin staff/departments, Doctor schedules/leaves (with row lock, rejecting conflicting shift edits & same-day leave with waiting patients), Walk-in & self-booking (7d window, 1h cancel cutoff, walk-in buffer slots, exclusion constraint, idempotency keys), check-in tokens, doctor cancellation, and **basic outbox relay (`FOR UPDATE SKIP LOCKED`)**.
2. **Milestone 2 — Clinical Records:** Nurse `TriagePatientDTO`, `start-vitals`, optimistic-locked vitals, `ready-for-doctor`, Doctor current/completed-visit-only history check, consultation completion + plain-text addendums + Rx-ready outbox event.
3. **Milestone 3 — Pharmacy & Batch Inventory:** Medicine catalog, batch restocking, 30-day expiry & `reorder_level` alerts, decoupled `mark-external`, locked `prescriptions` → `items(medicine_id, id)` → `batches(expiry_date, id)` FEFO dispensing.
4. **Milestone 4 — Emails, Live Updates & Hardening:** Full Asynq email handlers with Resend `Idempotency-Key` (`outbox_event_id`), daily stock digest, EOD `NO_SHOW` cleanup, Redis Pub/Sub + SSE live queue (with reconnect `/queue/live` reload), `audit_logs` query API, Testcontainers `-race` suite, and `k6` load benchmarks.
