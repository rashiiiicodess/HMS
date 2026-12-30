# Database Entity-Relationship (ER) Diagram — HMS

**Repository:** `github.com/rashiiiicodess/HMS`  
**References:** [PRD.md](./PRD.md) · [TECHNICAL_PLAN.md](./TECHNICAL_PLAN.md)  
**Database:** PostgreSQL 16 (`pgcrypto`, `btree_gist`)

---

## 1. Full Schema ER Diagram (OPD v1)

```mermaid
erDiagram
    %% ============================
    %% Auth & Organization
    %% ============================
    users {
        uuid id PK
        text clerk_user_id UK "single home; nullable until Clerk signup"
        text email UK "single home; nullable for walk-ins"
        user_role role "ADMIN|RECEPTIONIST|NURSE|DOCTOR|PHARMACIST|PATIENT"
        user_status status "INVITED|ACTIVE|DEACTIVATED"
        timestamptz deactivated_at "nullable; never hard-deleted"
        timestamptz created_at
        timestamptz updated_at
    }

    departments {
        uuid id PK
        text name UK
        text description
        boolean is_active
        timestamptz created_at
        timestamptz updated_at
    }

    doctor_profiles {
        uuid user_id PK, FK "-> users.id"
        uuid department_id FK "-> departments.id (exact 1 dept)"
        text full_name
        text phone
        text specialization
        text license_no UK
        timestamptz created_at
        timestamptz updated_at
    }

    staff_profiles {
        uuid user_id PK, FK "-> users.id (admin/receptionist/nurse/pharmacist)"
        text full_name
        text phone
        timestamptz created_at
        timestamptz updated_at
    }

    doctor_schedules {
        uuid id PK
        uuid doctor_id FK "-> doctor_profiles.user_id"
        smallint day_of_week "0=Sun..6=Sat"
        time start_time
        time end_time "CHECK end_time > start_time"
        int slot_duration_min
        int buffer_min
        boolean is_active
        timestamptz created_at
        timestamptz updated_at
    }

    doctor_walk_in_windows {
        uuid id PK
        uuid schedule_id FK "-> doctor_schedules.id"
        time start_time "within parent shift"
        time end_time "CHECK end_time > start_time (reception-only)"
    }

    doctor_leaves {
        uuid id PK
        uuid doctor_id FK "-> doctor_profiles.user_id"
        timestamptz start_at
        timestamptz end_at "CHECK end_at > start_at"
        text reason
        uuid created_by FK "-> users.id"
        timestamptz created_at
    }

    %% ============================
    %% Patients & Appointments
    %% ============================
    patients {
        uuid id PK
        uuid user_id UK, FK "-> users.id (login/email/clerk_user_id live in users)"
        text patient_code UK
        text full_name "single home for patient name"
        text phone "single home; required even for walk-ins"
        date dob
        text gender
        text blood_group
        text allergies
        text emergency_contact
        int version "optimistic lock"
        timestamptz created_at
        timestamptz updated_at
    }

    appointments {
        uuid id PK
        uuid patient_id FK "-> patients.id"
        uuid doctor_id FK "-> doctor_profiles.user_id"
        timestamptz slot_start
        timestamptz slot_end "EXCLUDE gist overlap"
        appointment_type appointment_type "SCHEDULED|WALK_IN"
        boolean is_walk_in_slot
        appointment_status status "BOOKED|LATE|CHECKED_IN|IN_VITALS|READY_FOR_DOCTOR|IN_CONSULTATION|COMPLETED|CANCELLED_*|NO_SHOW"
        date queue_date "hospital IANA timezone"
        int token_number "unique per doctor+date"
        text cancellation_reason
        uuid cancelled_by FK "nullable -> users.id"
        timestamptz cancelled_at
        uuid booked_by FK "-> users.id"
        int version "optimistic lock"
        timestamptz created_at
        timestamptz updated_at
    }

    appointment_status_events {
        uuid id PK
        uuid appointment_id FK "-> appointments.id"
        appointment_status from_status "nullable on initial create"
        appointment_status to_status
        uuid changed_by FK "nullable -> users.id (null = system job)"
        text reason
        timestamptz created_at
    }

    doctor_daily_counters {
        uuid doctor_id PK, FK "-> doctor_profiles.user_id"
        date queue_date PK
        int last_token
    }

    %% ============================
    %% Clinical Records (Milestone 2)
    %% ============================
    vitals {
        uuid id PK
        uuid appointment_id UK, FK "-> appointments.id"
        uuid nurse_id FK "-> users.id"
        int bp_systolic
        int bp_diastolic
        int pulse
        numeric temperature
        int spo2
        int resp_rate
        numeric height_cm
        numeric weight_kg
        text notes
        int version "optimistic lock"
        timestamptz created_at
        timestamptz updated_at
    }

    consultations {
        uuid id PK
        uuid appointment_id UK, FK "-> appointments.id (owns patient_id & doctor_id)"
        text symptoms
        text diagnosis
        text notes
        date follow_up_date
        timestamptz completed_at "locks record when set"
        timestamptz created_at
    }

    consultation_addendums {
        uuid id PK
        uuid consultation_id FK "-> consultations.id"
        uuid doctor_id FK "-> doctor_profiles.user_id"
        text content "plain text, immutable"
        timestamptz created_at
    }

    prescriptions {
        uuid id PK
        uuid consultation_id UK, FK "-> consultations.id (derives patient_id & doctor_id)"
        prescription_status status "PENDING|PARTIALLY_DISPENSED|DISPENSED|FULFILLED_EXTERNALLY"
        timestamptz created_at
        timestamptz updated_at
    }

    prescription_items {
        uuid id PK
        uuid prescription_id FK "-> prescriptions.id"
        uuid medicine_id FK "-> medicines.id"
        text dosage
        text frequency
        text duration
        int prescribed_qty "CHECK > 0"
        int dispensed_qty "CHECK 0 <= dispensed <= prescribed"
        text instructions
    }

    %% ============================
    %% Pharmacy & Inventory (Milestone 3)
    %% ============================
    medicines {
        uuid id PK
        text name
        text generic_name
        text form "tablet|syrup|injection|..."
        text strength
        text unit
        int reorder_level "low-stock threshold"
        boolean is_active
        timestamptz created_at
        timestamptz updated_at
    }

    medicine_batches {
        uuid id PK
        uuid medicine_id FK "-> medicines.id"
        text batch_number "UNIQUE (medicine_id, batch_number)"
        date expiry_date "FEFO order + 30d alert"
        int quantity "CHECK quantity >= 0"
        timestamptz received_at
    }

    dispense_records {
        uuid id PK
        uuid prescription_item_id FK "-> prescription_items.id"
        uuid batch_id FK "-> medicine_batches.id"
        uuid pharmacist_id FK "-> users.id"
        int quantity "CHECK quantity > 0"
        timestamptz dispensed_at
    }

    %% ============================
    %% Reliability & Governance
    %% ============================
    idempotency_keys {
        text key PK
        uuid actor_id PK, FK "-> users.id"
        text request_hash
        int status_code
        jsonb response_body
        timestamptz created_at
        timestamptz expires_at
    }

    outbox_events {
        uuid id PK "used as asynq TaskID & Resend Idempotency-Key"
        text event_type
        jsonb payload
        outbox_status status "PENDING|PUBLISHED|FAILED"
        int attempts
        text last_error
        timestamptz available_at
        timestamptz published_at
        timestamptz created_at
    }

    audit_logs {
        uuid id PK
        uuid actor_id FK "nullable -> users.id"
        user_role actor_role
        uuid patient_id FK "nullable -> patients.id (for chart-access queries)"
        text action
        text resource_type
        text resource_id
        jsonb metadata
        text ip_address
        text request_id
        timestamptz created_at
    }

    %% Relationships
    users ||--o| doctor_profiles : "is doctor"
    users ||--o| staff_profiles : "is non-doctor staff"
    users ||--o| patients : "has patient profile"
    departments ||--o{ doctor_profiles : "employs (exact 1 dept/doc)"
    doctor_profiles ||--o{ doctor_schedules : "defines shift"
    doctor_schedules ||--o{ doctor_walk_in_windows : "reserves reception-only times"
    doctor_profiles ||--o{ doctor_leaves : "blocks time"
    doctor_profiles ||--o{ doctor_daily_counters : "allocates tokens"
    doctor_profiles ||--o{ appointments : "assigned"
    patients ||--o{ appointments : "books"
    users ||--o{ appointments : "booked_by / cancelled_by"
    appointments ||--o{ appointment_status_events : "records transitions"
    users ||--o{ appointment_status_events : "changed_by"

    appointments ||--o| vitals : "triage vitals"
    users ||--o{ vitals : "recorded by nurse"
    appointments ||--o| consultations : "results in"
    consultations ||--o{ consultation_addendums : "post-completion notes"
    consultations ||--o| prescriptions : "generates"
    prescriptions ||--o{ prescription_items : "contains"
    medicines ||--o{ prescription_items : "prescribed"
    medicines ||--o{ medicine_batches : "stocked as"
    prescription_items ||--o{ dispense_records : "fulfilled by"
    medicine_batches ||--o{ dispense_records : "deducted from"
    users ||--o{ dispense_records : "dispensed by pharmacist"

    users ||--o{ idempotency_keys : "owns"
    users ||--o{ audit_logs : "performs"
    patients ||--o{ audit_logs : "subject of"
```

---

## 2. Key Design Decisions & Database Constraints

| Table | Constraint / Mechanism | Purpose |
| :--- | :--- | :--- |
| `users` vs `patients` | Single source of truth: `users` owns `clerk_user_id`, `email`, `role`, `status`; `patients` owns `full_name`, `phone`, and demographics. | Eliminates drift between duplicated login and patient contact columns. |
| `doctor_walk_in_windows` | Explicit `(schedule_id, start_time, end_time)` windows (plus `CHECK (end_time > start_time)`) | Defines **which exact times** are reserved for reception-only walk-in bookings instead of an ambiguous count. |
| `appointments` | `EXCLUDE USING gist (doctor_id WITH =, tstzrange(slot_start, slot_end, '[)') WITH &&)` where status in `BOOKED, LATE, CHECKED_IN, IN_VITALS, READY_FOR_DOCTOR, IN_CONSULTATION, COMPLETED` | Blocks overlapping bookings even if slot lengths change; keeps `COMPLETED` & `LATE` occupied. |
| `appointments` | `UNIQUE (doctor_id, queue_date, token_number)` | Guarantees unique daily queue token per doctor. |
| `appointment_status_events` | Immutable transition log `(appointment_id, from_status, to_status, changed_by, reason, created_at)` | Full timeline of who moved an appointment between statuses and when. |
| `consultations` & `prescriptions` | No duplicated `patient_id` or `doctor_id` — derived via `1:1` FK chain to `appointments` | Mathematically impossible for a consultation or prescription to disagree with its appointment. |
| `doctor_profiles` | `SELECT user_id FROM doctor_profiles WHERE user_id = $1 FOR UPDATE` | Serializes booking, reschedule, shift edits, and same-day leave on the doctor row. |
| `prescription_items` | `CHECK (dispensed_qty >= 0 AND dispensed_qty <= prescribed_qty)` | Prevents over-dispensing beyond the prescribed quantity. |
| `medicine_batches` | `UNIQUE (medicine_id, batch_number)` + `CHECK (quantity >= 0)` + `ORDER BY expiry_date, id FOR UPDATE` | Prevents duplicate batch rows, negative stock, and selects batches in deterministic FEFO order. |
| `prescriptions` → `prescription_items` → `medicine_batches` | Global lock order: `prescriptions` → `items (ORDER BY medicine_id, id)` → `batches (ORDER BY expiry_date, id)` | Prevents deadlocks across concurrent pharmacists dispensing overlapping medicines. |
| `users` | `CHECK` on `status = 'DEACTIVATED'` ↔ `deactivated_at IS NOT NULL` | Never hard-deletes departing staff; preserves chart attribution & audit trail. |
| `outbox_events` | Partial index on `(available_at, created_at) WHERE status = 'PENDING'` + `FOR UPDATE SKIP LOCKED` | Fast, non-blocking transactional outbox relay from Milestone 1 onward. |
| `audit_logs` | Append-only + nullable `patient_id` FK with index `(patient_id, created_at DESC)` | Fast *"who viewed this patient's record?"* compliance queries. |
