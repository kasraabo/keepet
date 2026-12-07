package app

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func (a *App) labWorkAction(w http.ResponseWriter, r *http.Request) {
	if !a.auth(w, r) {
		return
	}
	ctx := r.Context()
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		a.fail(w, r, "ثبت انجام نشد.", 500)
		return
	}
	defer tx.Rollback(ctx)
	fail := func(message string, status int) { tx.Rollback(ctx); a.fail(w, r, message, status) }
	b, err := scanBooking(tx.QueryRow(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=$1 FOR UPDATE", r.PathValue("id")))
	if err != nil || !b.LabJourney || b.Status == "draft" {
		fail("سفارش پیدا نشد.", 404)
		return
	}
	people, err := labPeople(ctx, tx, b)
	if err != nil {
		fail("سفارش پیدا نشد.", 404)
		return
	}
	u := sess(r).User
	owner, sampler, lab, ops := labWorkRoles(b, people, u)
	if !owner && !sampler && !lab && !ops {
		fail("سفارش پیدا نشد.", 404)
		return
	}
	action := r.FormValue("action")
	detail := strings.TrimSpace(r.FormValue("note"))
	if len(detail) > 6000 {
		fail("توضیحات را کوتاه‌تر کنید.", 400)
		return
	}
	event, sms := "", true
	paid := b.PaymentStatus == "paid" && b.RefundStatus == ""
	switch {
	case (action == "accept" || action == "reject") && (sampler || lab) && b.Status == "lab_pending":
		if b.StageDeadline == nil || !time.Now().Before(*b.StageDeadline) {
			fail("مهلت پاسخ تمام شده است.", 409)
			return
		}
		var canReply bool
		err = tx.QueryRow(ctx, `SELECT CASE WHEN $2 THEN sampler_confirmed_at IS NULL ELSE lab_confirmed_at IS NULL END FROM lab_journeys WHERE booking_id=$1`, b.ID, sampler).Scan(&canReply)
		if err != nil || !canReply {
			fail("پاسخ این نقش قبلاً ثبت شده است.", 409)
			return
		}
		role := "آزمایشگاه"
		if sampler {
			role = "نمونه‌بردار"
		}
		if action == "reject" {
			if detail == "" {
				fail("دلیل رد سفارش الزامی است.", 400)
				return
			}
			event = "lab_rejected"
			detail = role + " سفارش را رد کرد و اپراتور جایگزینی را پیگیری می‌کند. دلیل: " + detail
			_, err = tx.Exec(ctx, `UPDATE bookings SET status='request_rejected',stage_deadline=NULL,request_reason=$2 WHERE id=$1`, b.ID, detail)
		} else {
			_, err = tx.Exec(ctx, `UPDATE lab_journeys SET sampler_confirmed_at=CASE WHEN $2 THEN clock_timestamp() ELSE sampler_confirmed_at END,
    lab_confirmed_at=CASE WHEN NOT $2 THEN clock_timestamp() ELSE lab_confirmed_at END WHERE booking_id=$1`, b.ID, sampler)
			event = "lab_lab_confirmed"
			if sampler {
				event = "lab_sampler_confirmed"
			}
			detail = role + " درخواست را تأیید کرد."
			var both bool
			if err == nil {
				err = tx.QueryRow(ctx, `SELECT sampler_confirmed_at IS NOT NULL AND lab_confirmed_at IS NOT NULL FROM lab_journeys WHERE booking_id=$1`, b.ID).Scan(&both)
			}
			if err == nil && both {
				_, err = tx.Exec(ctx, `UPDATE bookings SET status='awaiting_payment',stage_deadline=LEAST(exact_time,clock_timestamp()+((approval_policy->>'payment_minutes')::integer)*interval '1 minute'),request_reason='' WHERE id=$1`, b.ID)
			}
			if err == nil && both {
				err = labProgress(ctx, tx, b, people, u.ID, event, detail, true)
				event, detail = "lab_payment_ready", "آزمایشگاه و نمونه‌بردار تأیید کردند. لینک پرداخت در پروندهٔ سفارش باز است."
			}
		}
	case action == "cancel" && owner && contains(labCancellable, b.Status):
		var changed pgconn.CommandTag
		changed, err = tx.Exec(ctx, `UPDATE bookings SET status='request_cancelled',stage_deadline=NULL,request_reason='درخواست به‌دست مشتری لغو شد.' WHERE id=$1 AND NOT EXISTS(SELECT 1 FROM lab_journeys WHERE booking_id=$1 AND replacement_booking_id IS NOT NULL)`, b.ID)
		if err == nil && changed.RowsAffected() != 1 {
			fail("برای این سفارش جایگزین ثبت شده است.", 409)
			return
		}
		event, detail = "lab_cancelled", "مشتری درخواست را لغو کرد."
	case action == "collect" && sampler && paid && b.Status == "in_progress":
		_, err = tx.Exec(ctx, `UPDATE lab_journeys SET collected_at=clock_timestamp(),collection_issue=$2 WHERE booking_id=$1`, b.ID, detail)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE bookings SET status='collected',completion_reported_at=(SELECT collected_at FROM lab_journeys WHERE booking_id=$1) WHERE id=$1`, b.ID)
		}
		event, detail = "lab_collected", "نمونه‌گیری تمام شد. نمونه‌بردار تا سه ساعت برای تحویل به آزمایشگاه فرصت دارد."
	case action == "receive" && lab && paid && b.Status == "collected":
		_, err = tx.Exec(ctx, `UPDATE lab_journeys SET received_at=clock_timestamp() WHERE booking_id=$1 AND collected_at IS NOT NULL`, b.ID)
		if err == nil {
			_, err = tx.Exec(ctx, "UPDATE bookings SET status='delivered' WHERE id=$1", b.ID)
		}
		event, detail = "lab_processing", "آزمایشگاه دریافت نمونه را ثبت کرد. آزمایش در حال انجام است."
	case action == "result" && lab && paid && b.Status == "delivered":
		if detail == "" || len(detail) > 6000 {
			fail("متن گزارش نتیجه لازم است.", 400)
			return
		}
		data, mt, name, fileErr := readHandover(r)
		if fileErr != nil {
			fail(strings.ReplaceAll(fileErr.Error(), "رسید", "نتیجه"), 400)
			return
		}
		report := token()
		_, err = tx.Exec(ctx, `INSERT INTO lab_reports(id,booking_id,body,filename,mime,data,uploaded_by,state,published_by,published_at)
   VALUES($1,$2,$3,$4,$5,$6,$7,'published',$7,clock_timestamp())`, report, b.ID, detail, strings.Replace(name, "handover", "result", 1), mt, data, u.ID)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE bookings SET status='result_ready',lab_report_id=$2,result=$3 WHERE id=$1`, b.ID, report, detail)
		}
		event, detail = "lab_result_ready", "نتیجهٔ آزمایش در بخش آزمایش‌ها منتشر شد."
	case action == "review" && paid:
		kind := r.FormValue("kind")
		var allowed bool
		err = tx.QueryRow(ctx, `SELECT CASE WHEN $2 IN ('customer_sampler','sampler_customer') THEN collected_at IS NOT NULL WHEN $2='lab_sampler' THEN received_at IS NOT NULL ELSE false END FROM lab_journeys WHERE booking_id=$1`, b.ID, kind).Scan(&allowed)
		score, _ := strconv.Atoi(normalize(r.FormValue("rating")))
		if err != nil || !allowed || !(owner && kind == "customer_sampler" || sampler && kind == "sampler_customer" || lab && kind == "lab_sampler") || score < 1 || score > 5 {
			fail("این فرم یا امتیاز در این مرحله معتبر نیست.", 409)
			return
		}
		_, err = tx.Exec(ctx, `INSERT INTO lab_journey_reviews(booking_id,kind,author_id,rating,note) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, b.ID, kind, u.ID, score, detail)
	case (action == "review_collection" || action == "review_delivery") && ops:
		_, err = tx.Exec(ctx, `UPDATE lab_journeys SET collection_reviewed_at=CASE WHEN $2='review_collection' AND collection_alert_at IS NOT NULL THEN COALESCE(collection_reviewed_at,clock_timestamp()) ELSE collection_reviewed_at END,
  delivery_reviewed_at=CASE WHEN $2='review_delivery' AND delivery_alert_at IS NOT NULL THEN COALESCE(delivery_reviewed_at,clock_timestamp()) ELSE delivery_reviewed_at END WHERE booking_id=$1`, b.ID, action)
	case action == "settle" && ops && paid && contains([]string{"delivered", "result_ready"}, b.Status) && b.SettlementApprovedAt == nil:
		_, err = tx.Exec(ctx, `UPDATE bookings SET settlement_approved_at=clock_timestamp(),completion_method='laboratory' WHERE id=$1`, b.ID)
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO booking_events(booking_id,actor_id,event,detail) VALUES($1,$2,'lab_settled','عملیات تحویل را برای تسویه تأیید کرد.')`, b.ID, u.ID)
		}
	case (action == "assign" || action == "replace") && ops:
		var id string
		id, err = a.reassignLabWork(ctx, tx, b, people, u.ID, action, r.FormValue("lab_id"), r.FormValue("slot"))
		if err == nil {
			err = tx.Commit(ctx)
		}
		if err != nil {
			fail("تخصیص ثبت نشد. دسترسی آزمایشگاه، تعرفه و زمان آزاد نمونه‌بردار را بررسی کنید.", 409)
			return
		}
		redirect(w, r, noticeURL("/lab-work/"+id, "درخواست برای تأیید آزمایشگاه و نمونه‌بردار ارسال شد."))
		return
	default:
		fail("این اقدام در مرحلهٔ فعلی یا برای نقش شما مجاز نیست.", 409)
		return
	}
	if err == nil && event != "" {
		err = labProgress(ctx, tx, b, people, u.ID, event, detail, sms)
	}
	if err == nil {
		err = tx.Commit(ctx)
	}
	if err != nil {
		fail("تغییر ثبت نشد. وضعیت درخواست را دوباره بررسی کنید.", 409)
		return
	}
	redirect(w, r, noticeURL("/lab-work/"+b.ID, "تغییر ثبت شد."))
}

func reconcileLabWork(ctx context.Context, tx pgx.Tx, b Booking, now time.Time, loc *time.Location) error {
	people, err := labPeople(ctx, tx, b)
	if err != nil {
		return err
	}
	if b.Status == "lab_pending" || b.Status == "awaiting_payment" {
		if b.StageDeadline == nil {
			return nil
		}
		if !now.Before(*b.StageDeadline) {
			detail := "مهلت پرداخت پایان یافت؛ اپراتور سفارش را پیگیری می‌کند."
			if b.Status == "lab_pending" {
				detail = "مهلت پاسخ تمام شد؛ درخواست برای جایگزینی به اپراتور ارجاع شد."
			}
			if _, err = tx.Exec(ctx, `UPDATE bookings SET status='request_expired',request_reason=$2,stage_deadline=NULL WHERE id=$1`, b.ID, detail); err != nil {
				return err
			}
			return labProgress(ctx, tx, b, people, "", "lab_expired", detail, true)
		}
		if b.Status == "awaiting_payment" {
			return nil
		}
		elapsed := 30*time.Minute - b.StageDeadline.Sub(now)
		if elapsed < 15*time.Minute {
			return nil
		}
		step := 1 + int((elapsed-15*time.Minute)/(5*time.Minute))
		var toSampler, toLab bool
		err = tx.QueryRow(ctx, `SELECT sampler_confirmed_at IS NULL AND sampler_reminder<$2,lab_confirmed_at IS NULL AND lab_reminder<$2 FROM lab_journeys WHERE booking_id=$1`, b.ID, step).Scan(&toSampler, &toLab)
		if err != nil || (!toSampler && !toLab) {
			return err
		}
		recipients := []string{}
		if toSampler {
			recipients = append(recipients, people.Sampler)
		}
		if toLab {
			recipients = append(recipients, people.Labs...)
		}
		if err = labNotify(ctx, tx, b, recipients, "lab_response_reminder", "درخواست آزمایش منتظر پاسخ شماست.", fmt.Sprintf("response-%d", step), true); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE lab_journeys SET sampler_reminder=CASE WHEN $2 THEN $4 ELSE sampler_reminder END,lab_reminder=CASE WHEN $3 THEN $4 ELSE lab_reminder END WHERE booking_id=$1`, b.ID, toSampler, toLab, step)
		return err
	}
	if b.PaymentStatus != "paid" || b.RefundStatus != "" || b.ExactTime == nil {
		return nil
	}
	if b.Status == "accepted" && !now.Before(b.ExactTime.Add(-30*time.Minute)) && now.Before(*b.ExactTime) {
		tag, err := tx.Exec(ctx, `UPDATE lab_journeys SET visit_reminded_at=clock_timestamp() WHERE booking_id=$1 AND visit_reminded_at IS NULL`, b.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			if err = labNotify(ctx, tx, b, []string{b.OwnerID, people.Sampler}, "lab_visit_reminder", "نوبت نمونه‌گیری نزدیک است.", "visit", true); err != nil {
				return err
			}
		}
	}
	if b.Status == "accepted" || b.Status == "in_progress" {
		t := b.ExactTime.In(loc)
		midnight := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
		if !now.Before(midnight) {
			tag, err := tx.Exec(ctx, `UPDATE lab_journeys SET collection_alert_at=clock_timestamp() WHERE booking_id=$1 AND collection_alert_at IS NULL`, b.ID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				return labAlert(ctx, tx, b, "lab_collect_alert", "پایان نمونه‌گیری تا نیمه‌شب به وقت تهران ثبت نشد.", "")
			}
		}
	}
	if b.Status == "collected" {
		tag, err := tx.Exec(ctx, `UPDATE lab_journeys SET delivery_alert_at=clock_timestamp() WHERE booking_id=$1 AND delivery_alert_at IS NULL AND collected_at+interval '3 hours'<=clock_timestamp()`, b.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return labAlert(ctx, tx, b, "lab_delivery_alert", "سه ساعت از پایان نمونه‌گیری گذشت و تحویل ثبت نشده است. موقعیت نمونه را پیگیری کنید.", people.Sampler)
		}
	}
	return nil
}

func labAlert(ctx context.Context, tx pgx.Tx, b Booking, event, detail, sampler string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO booking_events(booking_id,event,detail) VALUES($1,$2,$3)`, b.ID, event, detail); err != nil {
		return err
	}
	var staff []string
	if err := tx.QueryRow(ctx, "SELECT ARRAY(SELECT id FROM users WHERE role IN ('ops','admin'))").Scan(&staff); err != nil {
		return err
	}
	if err := labNotify(ctx, tx, b, staff, event, detail, event, false); err != nil {
		return err
	}
	return labNotify(ctx, tx, b, []string{sampler}, event, detail, event, true)
}

func (a *App) reconcileLabJourneys(ctx context.Context) error {
	rows, err := a.DB.Query(ctx, `SELECT b.id FROM bookings b JOIN lab_journeys j ON j.booking_id=b.id WHERE b.lab_journey AND (
  (b.status IN ('lab_pending','awaiting_payment') AND b.stage_deadline<=now()) OR
  (b.status='lab_pending' AND b.stage_deadline<=now()+interval '15 minutes' AND (
   (j.sampler_confirmed_at IS NULL AND j.sampler_reminder<1+floor(extract(epoch FROM (now()+interval '15 minutes'-b.stage_deadline))/300)) OR
   (j.lab_confirmed_at IS NULL AND j.lab_reminder<1+floor(extract(epoch FROM (now()+interval '15 minutes'-b.stage_deadline))/300)))) OR
  (b.payment_status='paid' AND b.refund_status='' AND (
   (b.status='accepted' AND j.visit_reminded_at IS NULL AND b.exact_time>now() AND b.exact_time<=now()+interval '30 minutes') OR
   (b.status IN ('accepted','in_progress') AND j.collection_alert_at IS NULL AND ((date_trunc('day',b.exact_time AT TIME ZONE 'Asia/Tehran')+interval '1 day') AT TIME ZONE 'Asia/Tehran')<=now()) OR
   (b.status='collected' AND j.delivery_alert_at IS NULL AND j.collected_at+interval '3 hours'<=now())
  ))) ORDER BY b.created_at,b.id LIMIT 200`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		tx, err := a.DB.Begin(ctx)
		if err != nil {
			return err
		}
		b, err := scanBooking(tx.QueryRow(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=$1 FOR UPDATE SKIP LOCKED", id))
		if err == nil {
			err = reconcileLabWork(ctx, tx, b, time.Now(), a.Location)
			if err == nil {
				err = tx.Commit(ctx)
			}
		}
		tx.Rollback(ctx)
		if err != nil && err != pgx.ErrNoRows {
			return err
		}
	}
	return nil
}
