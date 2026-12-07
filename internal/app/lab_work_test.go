package app

import (
	"bytes"
	"context"
	"html"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestLaboratoryJourney(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("isolated PostgreSQL required")
	}
	u, err := url.Parse(dsn)
	if err != nil || !strings.HasSuffix(u.Path, "_test") {
		t.Fatal("isolated test database required")
	}
	t.Setenv("DATABASE_URL", dsn)
	t.Setenv("APP_MODE", "development")
	t.Setenv("ADMIN_SETTINGS_KEY", "")
	t.Setenv("SETTINGS_KEY_FILE", filepath.Join(t.TempDir(), "settings.key"))
	ctx := context.Background()
	a, err := New(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := a.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := a.DB.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	exec("TRUNCATE users CASCADE;TRUNCATE business_config CASCADE;TRUNCATE laboratories,lab_tests,lab_packages,lab_package_items,lab_catalog CASCADE;INSERT INTO lab_catalog(id) VALUES(1)")
	if err = a.seed(ctx); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	actor := func(phone string) *browser { b := newBrowser(t, srv); b.login(phone); return b }
	owner, sampler, lab, ops, stranger := actor("09129991150"), actor("09120000004"), actor("09120000008"), actor("09120000001"), actor("09129991151")
	admin := actor("09120000005")
	post := func(b *browser, path string, v url.Values, want int) string {
		t.Helper()
		page, code := b.post(path, v)
		if code != want {
			t.Fatalf("%s got %d want %d: %.700s", path, code, want, page[max(0, strings.Index(page, "<main")):])
		}
		return page
	}
	get := func(b *browser, path string, want int) string {
		t.Helper()
		page, code := b.get(path)
		if code != want {
			t.Fatalf("%s got %d want %d: %.400s", path, code, want, page)
		}
		return page
	}
	upload := func(b *browser, path string, fields map[string]string, want int) string {
		t.Helper()
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		form.WriteField("csrf", b.csrf)
		for k, v := range fields {
			form.WriteField(k, v)
		}
		file, err := form.CreateFormFile("receipt", "test.pdf")
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(file, "%PDF-1.7\nminimal fixture\n%%EOF")
		form.Close()
		res, err := b.client.Post(b.base+path, form.FormDataContentType(), &body)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Fatalf("upload %s got %d want %d %.500s", path, res.StatusCode, want, raw)
		}
		return string(raw)
	}
	if !strings.Contains(get(sampler, "/provider", 200), "پنل اختصاصی نمونه‌بردار") {
		t.Fatal("sampler panel link missing")
	}
	get(admin, "/management/laboratories", 200)
	get(ops, "/ops?service=sampling", 200)
	create := func() (string, string, string) {
		t.Helper()
		body := post(owner, "/book/sampling", nil, 200)
		m := regexp.MustCompile(`/booking/([a-f0-9]{64})/step`).FindStringSubmatch(body)
		if len(m) != 2 {
			t.Fatal("missing draft")
		}
		id := m[1]
		path := "/booking/" + id
		body = post(owner, path+"/step", url.Values{"step": {"1"}, "pet_name": {"موچی"}, "species": {"cat"}, "age": {"۲ سال"}, "weight": {"۴"}, "area": {"vanak"}, "address": {"تهران ونک خیابان نمونه پلاک ۱"}, "sample": {"blood"}, "lab_notes": {"توضیحات مشتری"}}, 200)
		if !strings.Contains(body, "بارگذاری نسخه") {
			t.Fatal("prescription step missing")
		}
		post(owner, path+"/step", url.Values{"step": {"2"}}, 400)
		body = upload(owner, path+"/step", map[string]string{"step": "2"}, 200)
		choice := html.UnescapeString(field(body, "slot"))
		if choice == "" {
			t.Fatal("sampler slot missing")
		}
		body = post(owner, path+"/step", url.Values{"step": {"3"}, "slot": {choice}}, 200)
		key := field(body, "payment_key")
		if key == "" {
			t.Fatal("missing payment key")
		}
		post(owner, path+"/request", url.Values{"payment_key": {key}}, 200)
		return id, key, choice
	}
	id, key, _ := create()
	work := "/lab-work/" + id
	payment := "/booking/" + id + "/pay"
	action := func(b *browser, action string, want int) { post(b, work, url.Values{"action": {action}}, want) }
	get(stranger, work, 404)
	get(stranger, work+"/prescription", 404)
	get(sampler, work+"/prescription", 404)
	get(lab, work+"/prescription", 200)
	if strings.Contains(get(sampler, work, 200), "خیابان نمونه") {
		t.Fatal("prepayment address exposed")
	}
	if !strings.Contains(get(lab, "/notifications", 200), "درخواست آزمایش و نمونه‌گیری ثبت شد") {
		t.Fatal("lab notification missing")
	}
	post(owner, payment, url.Values{"payment_key": {key}}, 409)
	exec("UPDATE bookings SET stage_deadline=now()+interval '14 minutes' WHERE id=$1", id)
	if err = a.reconcileLabJourneys(ctx); err != nil {
		t.Fatal(err)
	}
	if err = a.reconcileLabJourneys(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count("SELECT count(*) FROM outbox WHERE kind='lab_response_reminder' AND booking_id=$1", id); n != 2 {
		t.Fatalf("expected one reminder per pending role, got %d", n)
	}
	action(sampler, "accept", 200)
	post(owner, payment, url.Values{"payment_key": {key}}, 409)
	exec("UPDATE bookings SET stage_deadline=now()+interval '9 minutes' WHERE id=$1", id)
	if err = a.reconcileLabJourneys(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count("SELECT count(*) FROM outbox WHERE kind='lab_response_reminder' AND booking_id=$1", id); n != 3 {
		t.Fatalf("only waiting lab should receive second reminder, got %d", n)
	}
	action(lab, "accept", 200)
	post(owner, payment, url.Values{"payment_key": {key}}, 200)
	if !strings.Contains(get(sampler, work, 200), "خیابان نمونه") {
		t.Fatal("confirmed order missing address")
	}
	action(lab, "receive", 409)
	timedCheck := func(now time.Time) {
		t.Helper()
		tx, e := a.DB.Begin(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer tx.Rollback(ctx)
		b, e := scanBooking(tx.QueryRow(ctx, "SELECT "+bookingColumns+" FROM bookings WHERE id=$1 FOR UPDATE", id))
		if e == nil {
			e = reconcileLabWork(ctx, tx, b, now, a.Location)
		}
		if e == nil {
			e = tx.Commit(ctx)
		}
		if e != nil {
			t.Fatal(e)
		}
	}
	var visit time.Time
	if err := a.DB.QueryRow(ctx, "SELECT exact_time FROM bookings WHERE id=$1", id).Scan(&visit); err != nil {
		t.Fatal(err)
	}
	timedCheck(visit.Add(-30 * time.Minute))
	timedCheck(visit.Add(-29 * time.Minute))
	if n := count("SELECT count(*) FROM outbox WHERE kind='lab_visit_reminder' AND booking_id=$1", id); n != 2 {
		t.Fatalf("visit reminders: %d", n)
	}
	local := visit.In(a.Location)
	timedCheck(time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, a.Location))
	if !strings.Contains(get(ops, work, 200), "اتمام نمونه‌گیری تا نیمه‌شب ثبت نشد") {
		t.Fatal("midnight flag missing")
	}

	fpath := "/bookings/" + id + "/fulfillment"
	post(sampler, fpath, url.Values{"action": {"arrived"}}, 200)
	var cipher []byte
	if err := a.DB.QueryRow(ctx, "SELECT code_cipher FROM arrival_challenges WHERE booking_id=$1", id).Scan(&cipher); err != nil {
		t.Fatal(err)
	}
	code, err := openIntegration("arrival:"+id, cipher)
	if err != nil || !strings.Contains(get(owner, work, 200), code) || strings.Contains(get(sampler, work, 200), ">"+code+"<") {
		t.Fatal("arrival code visibility")
	}
	post(sampler, fpath, url.Values{"action": {"verify_arrival"}, "code": {code}}, 200)
	post(sampler, work, url.Values{"action": {"collect"}, "note": {"شرح مشکل نمونه‌گیری"}}, 200)
	for _, review := range []struct {
		b    *browser
		kind string
	}{{owner, "customer_sampler"}, {sampler, "sampler_customer"}} {
		post(review.b, work, url.Values{"action": {"review"}, "kind": {review.kind}, "rating": {"۵"}}, 200)
	}
	exec("UPDATE lab_journeys SET collected_at=now()-interval '4 hours' WHERE booking_id=$1", id)
	if err = a.reconcileLabJourneys(ctx); err != nil {
		t.Fatal(err)
	}
	if err = a.reconcileLabJourneys(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count("SELECT count(*) FROM outbox WHERE booking_id=$1 AND kind='lab_delivery_alert'", id); n != 1 {
		t.Fatalf("expected one late delivery SMS, got %d", n)
	}
	if !strings.Contains(get(ops, work, 200), "پیگیری فوری") {
		t.Fatal("urgent operations alert missing")
	}
	action(lab, "receive", 200)
	post(lab, work, url.Values{"action": {"review"}, "kind": {"lab_sampler"}, "rating": {"4"}}, 200)
	upload(lab, work, map[string]string{"action": "result", "note": "گزارش نمونهٔ آزمایش"}, 200)
	action(admin, "settle", 200)
	if !strings.Contains(get(owner, work, 200), "گزارش نمونهٔ آزمایش") {
		t.Fatal("result missing")
	}
	if !strings.Contains(get(owner, "/lab-work", 200), "نتیجه آماده") {
		t.Fatal("customer laboratory listing missing")
	}
	var report string
	if err := a.DB.QueryRow(ctx, "SELECT lab_report_id FROM bookings WHERE id=$1", id).Scan(&report); err != nil {
		t.Fatal(err)
	}
	f := "/bookings/" + id + "/laboratory/" + report
	get(owner, f, 200)
	get(lab, f, 200)
	get(stranger, f, 404)
	get(sampler, f, 404)
	if n := count("SELECT count(*) FROM lab_journey_reviews WHERE booking_id=$1", id); n != 3 {
		t.Fatalf("expected three reviews, got %d", n)
	}
	if n := count("SELECT count(*) FROM lab_journeys j JOIN pets p ON p.id=j.pet_id JOIN bookings b ON b.id=j.booking_id WHERE b.id=$1 AND p.user_id=b.owner_id", id); n != 1 {
		t.Fatal("missing pet association")
	}
	for _, reason := range []string{"reject", "expire"} {
		rejected, _, choice := create()
		path := "/lab-work/" + rejected
		if reason == "reject" {
			post(lab, path, url.Values{"action": {"reject"}}, 400)
			post(lab, path, url.Values{"action": {"reject"}, "note": {"زمان نامناسب"}}, 200)
		} else {
			exec("UPDATE bookings SET stage_deadline=now()-interval '1 minute' WHERE id=$1", rejected)
			if err = a.reconcileLabJourneys(ctx); err != nil {
				t.Fatal(err)
			}
		}
		post(ops, path, url.Values{"action": {"replace"}, "lab_id": {"demo-lab"}, "slot": {choice}}, 200)
		if n := count("SELECT count(*) FROM lab_journeys j JOIN bookings b ON b.id=j.replacement_booking_id WHERE j.booking_id=$1 AND b.status='lab_pending'", rejected); n != 1 {
			t.Fatal("missing reassigned order")
		}
	}
	exec("INSERT INTO laboratories(id,name,address) VALUES('journey-alt','آزمایشگاه دوم','نشانی آزمایشگاه دوم'); INSERT INTO lab_tests(id,lab_id,name,sample,cost) SELECT 'journey-alt-blood','journey-alt',name,sample,cost+5000 FROM lab_tests WHERE id='blood'")
	post(ops, "/management/laboratories/members", url.Values{"action": {"grant"}, "lab": {"journey-alt"}, "phone": {"09129991152"}}, 403)
	post(admin, "/management/laboratories/members", url.Values{"action": {"grant"}, "lab": {"journey-alt"}, "phone": {"09129991152"}, "name": {"کاربر آزمایشگاه دوم"}}, 200)
	secondLab := actor("09129991152")
	assignID, assignKey, choice := create()
	assigned := "/lab-work/" + assignID
	if !strings.Contains(get(ops, assigned, 200), "منتظر تعیین آزمایشگاه") {
		t.Fatal("staff assignment missing")
	}
	get(lab, assigned, 404)
	post(ops, assigned, url.Values{"action": {"assign"}, "lab_id": {"journey-alt"}, "slot": {choice}}, 200)
	get(lab, assigned+"/prescription", 404)
	get(secondLab, assigned+"/prescription", 200)
	post(sampler, assigned, url.Values{"action": {"accept"}}, 200)
	post(secondLab, assigned, url.Values{"action": {"accept"}}, 200)
	post(owner, "/booking/"+assignID+"/pay", url.Values{"payment_key": {assignKey}}, 200)
	if n := count("SELECT lab_cost FROM bookings WHERE id=$1", assignID); n != 105000 {
		t.Fatalf("alternate laboratory pricing missing: %d", n)
	}
	post(admin, "/management/laboratories/members", url.Values{"action": {"revoke"}, "lab": {"journey-alt"}, "phone": {"09129991152"}}, 200)
	get(secondLab, assigned+"/prescription", 404)
	exec("UPDATE laboratories SET active=false WHERE id='journey-alt'")

}
