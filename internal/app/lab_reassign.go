package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// A different laboratory must offer every test in the selected package.
// Its own catalog supplies the price and address for the replacement quote.
func (a *App) availableLabQuotes(ctx context.Context, b Booking, base *LabQuote) ([]LabQuote, error) {
	rows, err := a.DB.Query(ctx, `SELECT l.id,l.name,l.address,l.revision,t.id,t.name,t.sample,t.cost,t.revision
 FROM laboratories l JOIN lab_tests t ON t.lab_id=l.id AND t.active
 WHERE l.active AND EXISTS(SELECT 1 FROM laboratory_members m JOIN users u ON u.id=m.user_id WHERE m.lab_id=l.id AND m.enabled AND u.role='laboratory') ORDER BY l.name,l.id,t.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type candidate struct {
		quote LabQuote
		tests map[string][]LabItem
	}
	var candidates []*candidate
	var current *candidate
	for rows.Next() {
		var l Laboratory
		var t LabItem
		if err = rows.Scan(&l.ID, &l.Name, &l.Address, &l.Revision, &t.ID, &t.Name, &t.Sample, &t.Cost, &t.Revision); err != nil {
			return nil, err
		}
		if current == nil || current.quote.LabID != l.ID {
			current = &candidate{quote: LabQuote{PackageID: b.Sample, PackageName: base.PackageName, Revision: base.Revision, LabID: l.ID, LabName: l.Name, LabAddress: l.Address, LabRevision: l.Revision}, tests: map[string][]LabItem{}}
			candidates = append(candidates, current)
		}
		key := t.Name + "\x00" + t.Sample
		current.tests[key] = append(current.tests[key], t)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := []LabQuote{}
	for _, c := range candidates {
		if c.quote.LabID == base.LabID {
			out = append(out, *base)
			continue
		}
		for _, expected := range base.Items {
			key := expected.Name + "\x00" + expected.Sample
			matches := c.tests[key]
			if len(matches) == 0 {
				break
			}
			match := matches[0]
			c.tests[key] = matches[1:]
			c.quote.Items = append(c.quote.Items, match)
			c.quote.Cost += match.Cost
		}
		if len(c.quote.Items) == len(base.Items) && c.quote.Cost <= 10000000000 {
			out = append(out, c.quote)
		}
	}
	return out, nil
}

func (a *App) loadLabReplacementOptions(ctx context.Context, b Booking, v *LabWorkView) error {
	q, err := a.labQuote(ctx, b.Sample)
	if err != nil {
		return nil
	}
	labs, err := a.availableLabQuotes(ctx, b, q)
	if err != nil {
		return err
	}
	for _, l := range labs {
		v.Labs = append(v.Labs, Laboratory{ID: l.LabID, Name: l.LabName, Address: l.LabAddress})
	}
	b.ProviderID = ""
	b.Status = "draft"
	slots, err := a.exactSlots(ctx, b)
	if err != nil {
		return err
	}
	// Limit the selector to the next available hours. Date groups and capacity
	// remain authoritative at submission time.
	v.Slots = slots[:min(len(slots), 180)]
	return nil
}

func (a *App) reassignLabWork(ctx context.Context, tx pgx.Tx, b Booking, old labParticipants, actor, action, labID, slotChoice string) (string, error) {
	expected := action == "assign" && b.Status == "lab_assignment" || action == "replace" && contains([]string{"request_rejected", "request_expired"}, b.Status)
	if !expected || b.PaymentStatus == "paid" {
		return "", fmt.Errorf("order cannot be reassigned")
	}
	var existing string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(replacement_booking_id,'') FROM lab_journeys WHERE booking_id=$1`, b.ID).Scan(&existing); err != nil {
		return "", err
	}
	if existing != "" {
		return existing, nil
	}
	if _, err := tx.Exec(ctx, "SELECT id FROM lab_catalog WHERE id=1 FOR SHARE"); err != nil {
		return "", err
	}
	base, err := a.labQuote(ctx, b.Sample)
	if err != nil {
		return "", err
	}
	choices, err := a.availableLabQuotes(ctx, b, base)
	if err != nil {
		return "", err
	}
	var lab *LabQuote
	for _, choice := range choices {
		if choice.LabID == labID {
			lab = &choice
			break
		}
	}
	if lab == nil {
		return "", fmt.Errorf("no compatible laboratory")
	}
	if !a.enabled(ctx, "service", "sampling") || !a.enabled(ctx, "area", b.Area) {
		return "", fmt.Errorf("area is unavailable")
	}
	provider, slot, start := b.ProviderID, b.AvailabilityID, b.ExactTime
	if slotChoice != "" {
		parts := strings.Split(slotChoice, "|")
		if len(parts) != 2 {
			return "", fmt.Errorf("invalid appointment")
		}
		t, e := time.Parse(time.RFC3339, parts[1])
		if e != nil {
			return "", e
		}
		slot, start = parts[0], &t
		if e = tx.QueryRow(ctx, `SELECT provider_id FROM availability WHERE id=$1 AND day<=(now() AT TIME ZONE 'Asia/Tehran')::date+90 AND mod(extract(epoch FROM ($2::timestamptz-((day+start_time) AT TIME ZONE 'Asia/Tehran'))),900)=0`, slot, t).Scan(&provider); e != nil {
			return "", e
		}
	}
	if start == nil || time.Until(*start) <= 30*time.Minute {
		return "", fmt.Errorf("invalid appointment time")
	}
	var sampler string
	if err = tx.QueryRow(ctx, `SELECT p.user_id FROM providers p JOIN users u ON u.id=p.user_id AND u.role='provider'
  WHERE p.id=$1 AND p.active AND p.verified AND p.service='sampling' AND $2=ANY(p.species) AND $3=ANY(p.areas) FOR SHARE OF p`, provider, b.Species, b.Area).Scan(&sampler); err != nil {
		return "", err
	}
	b.ProviderID, b.ExactTime, b.AvailabilityID = provider, start, slot
	q, err := a.quote(ctx, b)
	if err != nil || q.Lab == nil {
		return "", fmt.Errorf("quote unavailable")
	}
	q.Total += lab.Cost - q.Lab.Cost
	q.Lab = lab
	var policy []byte
	if err = tx.QueryRow(ctx, "SELECT to_jsonb(s) FROM booking_approval_settings s WHERE id=1 FOR SHARE").Scan(&policy); err != nil {
		return "", err
	}
	prior := b.ID
	if action == "replace" {
		b.ID = token()
		_, err = tx.Exec(ctx, `INSERT INTO bookings(id,session_token,owner_id,service,stage,pet_name,species,age,weight,answers,area,address,items,sample,consent,payment_key,request_flow,time_flow,fulfillment_flow,lab_flow,lab_journey,followup_id)
  SELECT $2,session_token,owner_id,service,4,pet_name,species,age,weight,answers,area,address,items,sample,consent,$3,true,true,true,true,true,followup_id FROM bookings WHERE id=$1`, prior, b.ID, token())
		if err == nil {
			_, err = tx.Exec(ctx, `INSERT INTO lab_journeys(booking_id,pet_id,prescription,prescription_mime,prescription_name) SELECT $2,pet_id,prescription,prescription_mime,prescription_name FROM lab_journeys WHERE booking_id=$1`, prior, b.ID)
		}
	}
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE bookings SET provider_id=$2,availability_id=$3,exact_time=$4,duration_minutes=$5,amount=$6,pricing_snapshot=$7,lab_cost=$8 WHERE id=$1`, b.ID, provider, slot, start, q.Minutes, q.Total, mustJSON(q), lab.Cost)
	if err != nil {
		return "", err
	}
	if err = labSubmitLocked(ctx, tx, b, q, policy, actor); err != nil {
		return "", err
	}
	if action == "replace" {
		if _, err = tx.Exec(ctx, `UPDATE lab_journeys SET replacement_booking_id=$2 WHERE booking_id=$1`, prior, b.ID); err != nil {
			return "", err
		}
		if b.FollowupID != "" {
			if _, err = tx.Exec(ctx, `UPDATE care_followups SET booking_id=$2,updated_at=now() WHERE id=$1 AND booking_id=$3`, b.FollowupID, b.ID, prior); err != nil {
				return "", err
			}
		}

		original := b
		original.ID = prior
		if err = labProgress(ctx, tx, original, old, actor, "lab_replaced", "اپراتور سفارش جایگزین را ثبت کرد. پروندهٔ سفارش را برای دیدن لینک درخواست جدید باز کنید.", true); err != nil {
			return "", err
		}
	}
	return b.ID, nil
}
