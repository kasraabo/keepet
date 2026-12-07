package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var labCancellable = []string{"lab_assignment", "lab_pending", "awaiting_payment", "request_rejected", "request_expired"}
var labAssignable = []string{"lab_assignment", "request_rejected", "request_expired"}

func labReviewTitle(kind string) string {
	switch kind {
	case "customer_sampler":
		return "نظر مشتری دربارهٔ نمونه‌بردار"
	case "sampler_customer":
		return "نظر نمونه‌بردار دربارهٔ مشتری"
	case "lab_sampler":
		return "نظر آزمایشگاه دربارهٔ نمونه‌بردار"
	}
	return ""
}

type labParticipants struct {
	LabID   string
	Sampler string
	Labs    []string
}

type labQueryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type LabWorkView struct {
	Owner, Sampler, Lab, Ops                                             bool
	LabName, LabAddress, Package, SamplerName, Notes, Prescription       string
	ReviewKind, CollectionIssue, ArrivalCode, ReplacementID              string
	HasChallenge, Reviewed                                               bool
	SamplerConfirmed, LabConfirmed, Collected, Received                  *time.Time
	CollectionAlert, DeliveryAlert, CollectionReviewed, DeliveryReviewed *time.Time
	Reports                                                              []LabReport
	Reviews                                                              []labJourneyReview
	Slots                                                                []Slot
	Labs                                                                 []Laboratory
}

type labJourneyReview struct {
	Kind, Note string
	Rating     int
}

func (a *App) seedLaboratoryMember(ctx context.Context) error {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	_, err = tx.Exec(ctx, "INSERT INTO users(id,phone,name,role) VALUES('demo-laboratory','09120000008','آزمایشگاه نمونه','laboratory') ON CONFLICT DO NOTHING")
	if err == nil {
		_, err = tx.Exec(ctx, "INSERT INTO laboratory_members(user_id,lab_id) SELECT id,'demo-lab' FROM users WHERE id='demo-laboratory' AND role='laboratory' ON CONFLICT DO NOTHING")
	}
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (a *App) saveLaboratoryMember(w http.ResponseWriter, r *http.Request) {
	if !a.auth(w, r, "admin") {
		return
	}
	ctx := r.Context()
	lab, name := r.FormValue("lab"), strings.TrimSpace(r.FormValue("name"))
	phone := normalize(r.FormValue("phone"))
	action := r.FormValue("action")
	if !phoneRE.MatchString(phone) || len(name) > 200 || !contains([]string{"grant", "revoke"}, action) {
		a.fail(w, r, "شمارهٔ معتبر، نام حساب و اقدام درست را وارد کنید.", 400)
		return
	}
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		a.fail(w, r, "ذخیره انجام نشد.", 500)
		return
	}
	defer tx.Rollback(ctx)
	if action == "grant" {
		var uid string
		err = tx.QueryRow(ctx, `INSERT INTO users(id,phone,name,role) VALUES($1,$2,$3,'laboratory')
   ON CONFLICT(phone) DO UPDATE SET name=CASE WHEN EXCLUDED.name='' THEN users.name ELSE EXCLUDED.name END
   WHERE users.role='laboratory' RETURNING id`, token(), phone, name).Scan(&uid)
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO laboratory_members(user_id,lab_id) VALUES($1,$2)
    ON CONFLICT(user_id) DO UPDATE SET lab_id=EXCLUDED.lab_id,enabled=true`, uid, lab)
		}
	} else {
		_, err = tx.Exec(ctx, `UPDATE laboratory_members SET enabled=false WHERE lab_id=$1 AND user_id=(SELECT id FROM users WHERE phone=$2 AND role='laboratory')`, lab, phone)
	}
	if err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO business_audit(actor_id,kind,target,after_data) VALUES($1,$2,$3,'{}')`, sess(r).User.ID, "laboratory_member_"+action, lab)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		tx.Rollback(ctx)
		a.fail(w, r, "آزمایشگاه معتبر و شمارهٔ اختصاصی حساب آزمایشگاه لازم است.", 409)
		return
	}
	redirect(w, r, noticeURL("/management/laboratories", "دسترسی آزمایشگاه به‌روزرسانی شد."))
}

func (a *App) saveLabPrescription(w http.ResponseWriter, r *http.Request, b Booking) {
	ctx := r.Context()
	data, mt, name, err := readHandover(r)
	if err != nil {
		a.fail(w, r, strings.ReplaceAll(err.Error(), "رسید", "نسخه"), 400)
		return
	}
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		a.fail(w, r, "نسخه ذخیره نشد.", 500)
		return
	}
	defer tx.Rollback(ctx)
	var pet string
	err = tx.QueryRow(ctx, `SELECT p.id FROM bookings b JOIN pets p ON p.id=b.answers->>'_pet_id' AND p.user_id=b.owner_id WHERE b.id=$1 AND b.owner_id=$2 AND b.status='draft' AND b.stage=2 FOR UPDATE OF b`, b.ID, sess(r).User.ID).Scan(&pet)
	if err == nil {
		_, err = tx.Exec(ctx, `INSERT INTO lab_journeys(booking_id,pet_id,prescription,prescription_mime,prescription_name) VALUES($1,$2,$3,$4,$5)
   ON CONFLICT(booking_id) DO UPDATE SET pet_id=EXCLUDED.pet_id,prescription=EXCLUDED.prescription,prescription_mime=EXCLUDED.prescription_mime,prescription_name=EXCLUDED.prescription_name`, b.ID, pet, data, mt, strings.Replace(name, "handover", "prescription", 1))
	}
	if err == nil {
		_, err = tx.Exec(ctx, "UPDATE bookings SET stage=3,provider_id=NULL,availability_id=NULL WHERE id=$1", b.ID)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		tx.Rollback(ctx)
		a.fail(w, r, "نسخه ذخیره نشد. مشخصات پت و مرحلهٔ درخواست را بررسی کنید.", 409)
		return
	}
	redirect(w, r, "/booking/"+b.ID)
}

func labPeople(ctx context.Context, db labQueryer, b Booking) (labParticipants, error) {
	var p labParticipants
	err := db.QueryRow(ctx, `SELECT COALESCE(j.lab_id,''),COALESCE(pr.user_id,''),
  ARRAY(SELECT m.user_id FROM laboratory_members m JOIN users u ON u.id=m.user_id WHERE m.lab_id=j.lab_id AND m.enabled AND u.role='laboratory' ORDER BY m.user_id)
  FROM lab_journeys j LEFT JOIN providers pr ON pr.id=$2 WHERE j.booking_id=$1`, b.ID, b.ProviderID).Scan(&p.LabID, &p.Sampler, &p.Labs)
	return p, err
}

func labNotify(ctx context.Context, tx pgx.Tx, b Booking, to []string, event, details, key string, sms bool) error {
	for _, recipient := range to {
		if recipient == "" {
			continue
		}
		id := "lab:" + b.ID + ":" + key + ":" + recipient
		_, err := tx.Exec(ctx, `INSERT INTO notifications(user_id,booking_id,kind,event,event_key) VALUES($1,$2,'lab_journey',$3,$4) ON CONFLICT DO NOTHING`, recipient, b.ID, event, id)
		if err != nil {
			return err
		}
		if sms {
			_, err = tx.Exec(ctx, `INSERT INTO outbox(booking_id,user_id,kind,payload,dedup_key,status) VALUES($1,$2,$3,$4,$5,'local') ON CONFLICT DO NOTHING`,
				b.ID, recipient, event, mustJSON(map[string]string{"channel": "sms", "delivery": "not_sent", "detail": details, "path": "/lab-work/" + b.ID}), id)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func labProgress(ctx context.Context, tx pgx.Tx, b Booking, p labParticipants, actor, event, detail string, sms bool) error {
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO booking_events(booking_id,actor_id,event,detail) VALUES($1,NULLIF($2,''),$3,$4) RETURNING id`, b.ID, actor, event, detail).Scan(&id)
	if err != nil {
		return err
	}
	var staff []string
	if err = tx.QueryRow(ctx, "SELECT ARRAY(SELECT id FROM users WHERE role IN ('ops','admin'))").Scan(&staff); err != nil {
		return err
	}
	recipients := append([]string{b.OwnerID, p.Sampler}, p.Labs...)
	if err = labNotify(ctx, tx, b, recipients, event, detail, strconv.FormatInt(id, 10), sms); err != nil {
		return err
	}
	return labNotify(ctx, tx, b, staff, event, detail, strconv.FormatInt(id, 10), false)
}

func labSubmitLocked(ctx context.Context, tx pgx.Tx, b Booking, q PriceQuote, policy []byte, actor string) error {
	if q.Lab == nil || b.ExactTime == nil || time.Until(*b.ExactTime) <= 30*time.Minute {
		return fmt.Errorf("زمان یا آزمایشگاه قابل انتخاب نیست")
	}
	tag, err := tx.Exec(ctx, `UPDATE lab_journeys j SET lab_id=$2 WHERE j.booking_id=$1 AND EXISTS(SELECT 1 FROM pets p WHERE p.id=j.pet_id AND p.user_id=$3)`, b.ID, q.Lab.LabID, b.OwnerID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("نسخه و پروفایل پت لازم است")
	}
	people, err := labPeople(ctx, tx, b)
	if err != nil {
		return err
	}
	if people.Sampler == "" || len(people.Labs) == 0 {
		return fmt.Errorf("حساب آزمایشگاه یا نمونه‌بردار فعال در دسترس نیست")
	}
	if _, err = tx.Exec(ctx, `UPDATE bookings SET status='lab_pending',submitted_at=clock_timestamp(),provider_requested_at=clock_timestamp(),stage_deadline=clock_timestamp()+interval '30 minutes',requires_ops_approval=false,approval_policy=$2,provider_due=$3,commission_bps=COALESCE((SELECT (data->>'commission')::integer FROM business_config WHERE kind='service' AND id='sampling'),0),completion_hours=(SELECT completion_hours FROM fulfillment_settings WHERE id=1) WHERE id=$1`, b.ID, policy, q.Base); err != nil {
		return err
	}
	return labProgress(ctx, tx, b, people, actor, "lab_submitted", "درخواست آزمایش و نمونه‌گیری ثبت شد. آزمایشگاه و نمونه‌بردار ۳۰ دقیقه برای پاسخ فرصت دارند.", true)
}

func labWorkRoles(b Booking, p labParticipants, u *User) (owner, sampler, lab, ops bool) {
	return b.OwnerID == u.ID, u.Role == "provider" && p.Sampler == u.ID && b.Status != "lab_assignment", u.Role == "laboratory" && contains(p.Labs, u.ID), contains([]string{"ops", "admin"}, u.Role)
}

func (a *App) labWorkPanel(w http.ResponseWriter, r *http.Request) {
	if !a.auth(w, r) {
		return
	}
	u := sess(r).User
	p := a.page(r, "آزمایش‌ها و نمونه‌گیری در محل")
	p.LabWork = &LabWorkView{Owner: u.Role == "owner", Sampler: u.Role == "provider", Lab: u.Role == "laboratory", Ops: contains([]string{"ops", "admin"}, u.Role)}
	var err error
	switch {
	case p.LabWork.Ops:
		p.Bookings, err = a.bookings(r.Context(), "lab_journey AND status<>'draft'")
	case p.LabWork.Lab:
		p.Bookings, err = a.bookings(r.Context(), `lab_journey AND status<>'draft' AND EXISTS(SELECT 1 FROM lab_journeys j JOIN laboratory_members m ON m.lab_id=j.lab_id WHERE j.booking_id=bookings.id AND m.enabled AND m.user_id=$1)`, u.ID)
	case p.LabWork.Sampler:
		p.Bookings, err = a.bookings(r.Context(), `lab_journey AND status<>'draft' AND status<>'lab_assignment' AND provider_id IN (SELECT id FROM providers WHERE user_id=$1 AND service='sampling')`, u.ID)
	default:
		p.LabWork.Owner = true
		p.Bookings, err = a.bookings(r.Context(), `service='sampling' AND status<>'draft' AND owner_id=$1 AND ($2='' OR EXISTS(SELECT 1 FROM lab_journeys j WHERE j.booking_id=bookings.id AND j.pet_id=$2))`, u.ID, r.URL.Query().Get("pet"))
	}
	if err == nil && p.LabWork.Ops {
		err = a.loadLabFlags(r.Context(), &p)
	}

	if err != nil {
		a.fail(w, r, "فهرست سفارش‌ها بارگذاری نشد.", 500)
		return
	}
	a.render(w, r, "lab-work-panel", p)
}

func (a *App) loadLabFlags(ctx context.Context, p *Page) error {
	var ids []string
	for _, b := range p.Bookings {
		if b.LabJourney {
			ids = append(ids, b.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := a.DB.Query(ctx, `SELECT j.booking_id, CASE
 WHEN j.delivery_alert_at IS NOT NULL AND j.delivery_reviewed_at IS NULL THEN 'پیگیری فوری تحویل نمونه'
 WHEN j.collection_alert_at IS NOT NULL AND j.collection_reviewed_at IS NULL THEN 'پایان نمونه‌گیری نیاز به پیگیری دارد'
 WHEN b.status IN ('request_rejected','request_expired') AND j.replacement_booking_id IS NULL THEN 'در صف جایگزینی'
 ELSE '' END
 FROM lab_journeys j JOIN bookings b ON b.id=j.booking_id WHERE j.booking_id=ANY($1)`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	p.LabFlags = make(map[string]string)
	for rows.Next() {
		var id, flag string
		if err = rows.Scan(&id, &flag); err != nil {
			return err
		}
		p.LabFlags[id] = flag
	}
	return rows.Err()
}

func (a *App) labWorkOrder(w http.ResponseWriter, r *http.Request) {
	if !a.auth(w, r) {
		return
	}
	ctx := r.Context()
	b, err := a.getBooking(r)
	if err != nil || !b.LabJourney || b.Status == "draft" {
		a.fail(w, r, "سفارش پیدا نشد.", 404)
		return
	}
	people, err := labPeople(ctx, a.DB, b)
	if err != nil {
		a.fail(w, r, "سفارش پیدا نشد.", 404)
		return
	}
	v := &LabWorkView{}
	v.Owner, v.Sampler, v.Lab, v.Ops = labWorkRoles(b, people, sess(r).User)
	if !v.Owner && !v.Sampler && !v.Lab && !v.Ops {
		a.fail(w, r, "سفارش پیدا نشد.", 404)
		return
	}
	p := a.page(r, "پیگیری آزمایش و نمونه‌گیری")
	p.Booking = &b
	p.LabWork = v
	var raw []byte
	err = a.DB.QueryRow(ctx, `SELECT b.pricing_snapshot,COALESCE(pr.name,''),j.prescription_name,j.sampler_confirmed_at,j.lab_confirmed_at,j.collected_at,j.received_at,j.collection_issue,j.collection_alert_at,j.delivery_alert_at,j.collection_reviewed_at,j.delivery_reviewed_at,COALESCE(j.replacement_booking_id,'')
  FROM lab_journeys j JOIN bookings b ON b.id=j.booking_id LEFT JOIN providers pr ON pr.id=b.provider_id WHERE j.booking_id=$1`, b.ID).Scan(&raw, &v.SamplerName, &v.Prescription, &v.SamplerConfirmed, &v.LabConfirmed, &v.Collected, &v.Received, &v.CollectionIssue, &v.CollectionAlert, &v.DeliveryAlert, &v.CollectionReviewed, &v.DeliveryReviewed, &v.ReplacementID)
	var quote PriceQuote
	if err != nil || json.Unmarshal(raw, &quote) != nil || quote.Lab == nil {
		a.fail(w, r, "جزئیات سفارش بارگذاری نشد.", 500)
		return
	}
	v.LabName, v.LabAddress, v.Package = quote.Lab.LabName, quote.Lab.LabAddress, quote.Lab.PackageName
	p.Pricing = &quote
	if b.PaymentStatus == "paid" && b.RefundStatus == "" && b.Status == "accepted" && (v.Owner || v.Sampler) {
		var cipher []byte
		err = a.DB.QueryRow(ctx, `SELECT code_cipher FROM arrival_challenges WHERE booking_id=$1 AND consumed_at IS NULL AND expires_at>now() AND attempts<max_attempts`, b.ID).Scan(&cipher)
		v.HasChallenge = err == nil
		if v.Owner && v.HasChallenge {
			v.ArrivalCode, err = openIntegration("arrival:"+b.ID, cipher)
		}
		if err != nil && err != pgx.ErrNoRows {
			a.fail(w, r, "کد حضور بارگذاری نشد.", 500)
			return
		}
	}
	if b.PaymentStatus == "paid" && b.RefundStatus == "" {
		switch {
		case v.Owner && v.Collected != nil:
			v.ReviewKind = "customer_sampler"
		case v.Sampler && v.Collected != nil:
			v.ReviewKind = "sampler_customer"
		case v.Lab && v.Received != nil:
			v.ReviewKind = "lab_sampler"
		}
	}
	if v.ReviewKind != "" {
		if err = a.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM lab_journey_reviews WHERE booking_id=$1 AND kind=$2)`, b.ID, v.ReviewKind).Scan(&v.Reviewed); err != nil {
			a.fail(w, r, "وضعیت فرم نظرسنجی بارگذاری نشد.", 500)
			return
		}
	}
	if err = a.loadLabWorkHistory(ctx, &p); err != nil {
		a.fail(w, r, "سوابق سفارش بارگذاری نشد.", 500)
		return
	}
	if v.Ops && v.ReplacementID == "" && contains([]string{"lab_assignment", "request_rejected", "request_expired"}, b.Status) {
		if err = a.loadLabReplacementOptions(ctx, b, v); err != nil {
			a.fail(w, r, "گزینه‌های جایگزینی بارگذاری نشد.", 500)
			return
		}
	}
	a.render(w, r, "lab-work-order", p)
}

func (a *App) loadLabWorkHistory(ctx context.Context, p *Page) error {
	b, v := p.Booking, p.LabWork
	rows, err := a.DB.Query(ctx, `SELECT event,detail,created_at FROM booking_events WHERE booking_id=$1 AND ($2 OR event NOT IN ('lab_collect_alert','lab_delivery_alert','lab_followup_reviewed','lab_settled','lab_review')) ORDER BY id`, b.ID, v.Ops)
	if err != nil {
		return err
	}
	p.Events, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Event])
	if err != nil {
		return err
	}
	if v.Owner || v.Lab || v.Ops {
		rows, err = a.DB.Query(ctx, `SELECT id,body,filename,state,created_at,published_at FROM lab_reports WHERE booking_id=$1 AND state='published' ORDER BY created_at DESC`, b.ID)
		if err != nil {
			return err
		}
		v.Reports, err = pgx.CollectRows(rows, pgx.RowToStructByPos[LabReport])
		if err != nil {
			return err
		}
	}
	if v.Ops {
		rows, err = a.DB.Query(ctx, `SELECT kind,note,rating FROM lab_journey_reviews WHERE booking_id=$1 ORDER BY submitted_at`, b.ID)
		if err != nil {
			return err
		}
		v.Reviews, err = pgx.CollectRows(rows, pgx.RowToStructByPos[labJourneyReview])
	}
	return err
}

func (a *App) labWorkPrescription(w http.ResponseWriter, r *http.Request) {
	if !a.auth(w, r) {
		return
	}
	u := sess(r).User
	var data []byte
	var mt, name string
	err := a.DB.QueryRow(r.Context(), `SELECT j.prescription,j.prescription_mime,j.prescription_name FROM lab_journeys j JOIN bookings b ON b.id=j.booking_id
  WHERE b.id=$1 AND (b.owner_id=$2 OR (b.status<>'draft' AND ($3 IN ('admin','ops') OR ($3='laboratory' AND EXISTS(SELECT 1 FROM laboratory_members m WHERE m.lab_id=j.lab_id AND m.user_id=$2 AND m.enabled)) OR ($3='provider' AND b.payment_status='paid' AND b.refund_status='' AND EXISTS(SELECT 1 FROM providers p WHERE p.id=b.provider_id AND p.user_id=$2)))))`, r.PathValue("id"), u.ID, u.Role).Scan(&data, &mt, &name)
	if err != nil {
		a.fail(w, r, "فایل در دسترس نیست.", 404)
		return
	}
	servePrivateLabFile(w, data, mt, name)
}
