ALTER TABLE bookings ADD COLUMN lab_journey boolean NOT NULL DEFAULT false CHECK(NOT lab_journey OR (service='sampling' AND lab_flow AND time_flow AND request_flow));

CREATE TABLE laboratory_members (
 user_id text PRIMARY KEY REFERENCES users(id),
 lab_id text NOT NULL REFERENCES laboratories(id),
 enabled boolean NOT NULL DEFAULT true
);
CREATE INDEX laboratory_members_lab ON laboratory_members(lab_id) WHERE enabled;

CREATE TABLE lab_journeys (
 booking_id text PRIMARY KEY REFERENCES bookings(id),
 lab_id text REFERENCES laboratories(id),
 replacement_booking_id text REFERENCES bookings(id),
 pet_id text REFERENCES pets(id) ON DELETE SET NULL,
 prescription bytea NOT NULL CHECK(octet_length(prescription) BETWEEN 1 AND 8388608),
 prescription_mime text NOT NULL,
 prescription_name text NOT NULL,
 sampler_confirmed_at timestamptz,
 lab_confirmed_at timestamptz,
 sampler_reminder integer NOT NULL DEFAULT 0,
 lab_reminder integer NOT NULL DEFAULT 0,
 visit_reminded_at timestamptz,
 collected_at timestamptz,
 collection_issue text NOT NULL DEFAULT '',
 received_at timestamptz,
 collection_alert_at timestamptz,
 delivery_alert_at timestamptz,
 collection_reviewed_at timestamptz,
 delivery_reviewed_at timestamptz
);
CREATE INDEX lab_journeys_lab ON lab_journeys(lab_id);

CREATE TABLE lab_journey_reviews (
 booking_id text NOT NULL REFERENCES lab_journeys(booking_id),
 kind text NOT NULL CHECK(kind IN ('customer_sampler','sampler_customer','lab_sampler')),
 author_id text NOT NULL REFERENCES users(id),
 rating integer NOT NULL CHECK(rating BETWEEN 1 AND 5),
 note text NOT NULL DEFAULT '',
 submitted_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(booking_id,kind)
);

CREATE OR REPLACE FUNCTION booking_holds_capacity(p_payment text,p_status text,p_deadline timestamptz) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT (p_payment='paid' AND p_status NOT IN ('cancelled','cancel_requested')) OR (p_status IN ('awaiting_payment','lab_pending') AND p_deadline>now())
$$;

CREATE FUNCTION lab_journey_guard() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.lab_journey<>NEW.lab_journey AND OLD.status<>'draft' THEN RAISE EXCEPTION 'laboratory journey is immutable'; END IF;
 IF NEW.lab_journey AND NEW.status IN ('awaiting_payment','accepted','in_progress','collected','delivered','result_ready') AND NOT EXISTS (
   SELECT 1 FROM lab_journeys WHERE booking_id=NEW.id AND sampler_confirmed_at IS NOT NULL AND lab_confirmed_at IS NOT NULL
 ) THEN RAISE EXCEPTION 'both laboratory confirmations are required'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER lab_journey_guard BEFORE UPDATE ON bookings FOR EACH ROW EXECUTE FUNCTION lab_journey_guard();

CREATE OR REPLACE FUNCTION booking_settlement_ready(b bookings) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT COALESCE((CASE WHEN NOT b.fulfillment_flow THEN b.status IN ('completed','result_ready')
 WHEN b.service='vet' THEN b.status='completed' AND EXISTS(SELECT 1 FROM consultation_chats c JOIN consultation_vet_forms f ON f.chat_id=c.id WHERE c.booking_id=b.id AND trim(f.symptoms)<>'' AND trim(f.diagnosis)<>'' AND trim(f.prescription)<>'')
 WHEN b.service='grooming' THEN b.status='completed' AND b.attendance_verified_at IS NOT NULL AND b.settlement_approved_at IS NOT NULL AND b.completion_reported_at IS NOT NULL AND NOT b.fulfillment_disputed AND ((b.completion_method='customer' AND b.completion_confirmed_by=b.owner_id) OR (b.completion_method='automatic' AND b.completion_deadline<=now()))
 WHEN b.lab_journey THEN b.status IN ('delivered','result_ready') AND b.attendance_verified_at IS NOT NULL AND b.settlement_approved_at IS NOT NULL AND NOT b.fulfillment_disputed AND EXISTS(SELECT 1 FROM lab_journeys j WHERE j.booking_id=b.id AND j.received_at IS NOT NULL)
 WHEN b.service='sampling' THEN b.status IN ('delivered','result_ready') AND b.attendance_verified_at IS NOT NULL AND b.receipt_approved_at IS NOT NULL AND b.settlement_approved_at IS NOT NULL AND NOT b.fulfillment_disputed AND EXISTS(SELECT 1 FROM handover_receipts r WHERE r.id=b.handover_receipt_id AND r.booking_id=b.id AND r.state='approved' AND r.reviewed_by=b.receipt_approved_by AND r.reviewed_at=b.receipt_approved_at)
 ELSE false END),false)
$$;
CREATE OR REPLACE FUNCTION booking_referral_ready(b bookings) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT CASE WHEN b.fulfillment_flow THEN booking_settlement_ready(b) ELSE ((b.service='sampling' AND b.status='result_ready') OR (b.service<>'sampling' AND b.status='completed')) END
$$;
CREATE OR REPLACE FUNCTION fulfillment_guard() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
 IF NOT OLD.fulfillment_flow THEN RETURN NEW; END IF;
 IF NOT NEW.fulfillment_flow THEN
  IF OLD.status='draft' AND OLD.submitted_at IS NULL AND OLD.payment_status<>'paid' THEN RETURN NEW; END IF;
  RAISE EXCEPTION 'fulfillment cannot be disabled';
 END IF;
 IF OLD.submitted_at IS NOT NULL AND NEW.completion_hours<>OLD.completion_hours THEN RAISE EXCEPTION 'completion policy is immutable'; END IF;
 IF OLD.attendance_verified_at IS NULL AND NEW.attendance_verified_at IS NOT NULL AND (NEW.payment_status<>'paid' OR NOT EXISTS(SELECT 1 FROM arrival_challenges c WHERE c.booking_id=NEW.id AND c.consumed_at=NEW.attendance_verified_at)) THEN RAISE EXCEPTION 'consumed arrival challenge required'; END IF;
 IF OLD.attendance_verified_at IS NOT NULL AND NEW.attendance_verified_at IS DISTINCT FROM OLD.attendance_verified_at THEN RAISE EXCEPTION 'attendance is immutable'; END IF;
 IF OLD.settlement_approved_at IS NOT NULL AND (NEW.settlement_approved_at IS DISTINCT FROM OLD.settlement_approved_at OR NEW.attendance_verified_at IS DISTINCT FROM OLD.attendance_verified_at OR NEW.receipt_approved_at IS DISTINCT FROM OLD.receipt_approved_at OR NEW.handover_receipt_id IS DISTINCT FROM OLD.handover_receipt_id OR NEW.fulfillment_disputed IS DISTINCT FROM OLD.fulfillment_disputed OR NEW.completion_reported_at IS DISTINCT FROM OLD.completion_reported_at OR NEW.completion_deadline IS DISTINCT FROM OLD.completion_deadline OR NEW.receipt_approved_by IS DISTINCT FROM OLD.receipt_approved_by OR NEW.completion_method IS DISTINCT FROM OLD.completion_method OR NEW.completion_confirmed_by IS DISTINCT FROM OLD.completion_confirmed_by) THEN RAISE EXCEPTION 'settled service evidence is immutable'; END IF;
 IF NEW.service IN ('grooming','sampling') AND NEW.status IN ('in_progress','awaiting_customer','collected','delivery_pending','delivered','completed','result_ready') AND NEW.attendance_verified_at IS NULL THEN RAISE EXCEPTION 'verified attendance required'; END IF;
 IF NEW.lab_journey AND NEW.status IN ('delivered','result_ready') AND NOT EXISTS(SELECT 1 FROM lab_journeys j WHERE j.booking_id=NEW.id AND j.received_at IS NOT NULL) THEN RAISE EXCEPTION 'laboratory reception required'; END IF;
 IF NEW.service='sampling' AND NOT NEW.lab_journey AND NEW.status IN ('delivered','result_ready') AND (NEW.receipt_approved_at IS NULL OR NOT EXISTS(SELECT 1 FROM handover_receipts r WHERE r.id=NEW.handover_receipt_id AND r.booking_id=NEW.id AND r.state='approved')) THEN RAISE EXCEPTION 'approved handover required'; END IF;
 IF NEW.status='completed' AND NOT booking_settlement_ready(NEW) THEN RAISE EXCEPTION 'service not ready to settle'; END IF;
 RETURN NEW;
END $$;

UPDATE business_config SET data=jsonb_set(data,'{name}',to_jsonb('آزمایشگاه و نمونه‌گیری در محل'::text)) WHERE kind='service' AND id='sampling' AND data->>'name'='نمونه‌برداری در منزل';
