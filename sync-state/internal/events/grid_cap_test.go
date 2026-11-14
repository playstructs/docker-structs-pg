package events

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestHandler_GridConnectionCapacityMaximum(t *testing.T) {
	conn := connect(t)
	inTx(t, conn, func(tx pgx.Tx) {
		ctx := context.Background()
		const id = "15-4-999823"
		apply := func(value string) error {
			return (gridHandler{}).Handle(ctx, tx, bctx(), mustJSON(t, map[string]string{"attributeId": id, "value": value}))
		}
		read := func(want string) string {
			t.Helper()
			var label, value, tid string
			if err := tx.QueryRow(ctx, `SELECT attribute_type,val::text,ctid::text FROM structs.grid WHERE id=$1`, id).Scan(&label, &value, &tid); err != nil {
				t.Fatal(err)
			}
			if label != "connectionCapacityMaximum" || value != want {
				t.Fatalf("label=%s value=%s want=%s", label, value, want)
			}
			return tid
		}
		for _, value := range []string{"18446744073709551615", "9007199254740993", "0"} {
			if err := apply(value); err != nil {
				t.Fatal(err)
			}
			tid := read(value)
			if err := apply(value); err != nil {
				t.Fatal(err)
			}
			if read(value) != tid {
				t.Fatal("identical replay rewrote cap")
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE structs.grid SET attribute_type='wrong' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if err := apply("0"); err != nil {
			t.Fatal(err)
		}
		read("0")
		for _, value := range []string{"-1", "1.5", "18446744073709551616", "invalid"} {
			if err := apply(value); err == nil {
				t.Fatalf("accepted invalid cap %q", value)
			}
		}
		if err := apply(""); err != nil {
			t.Fatal(err)
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM structs.grid WHERE id=$1)`, id).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatal("delete retained cap")
		}
	})
}

func TestGridCapNotification(t *testing.T) {
	conn := connect(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Session-local table exercises the real trigger without committing fixture
	// rows to the application's grid or requiring a live relay.
	_, err := conn.Exec(ctx, `LISTEN grass;
CREATE TEMP TABLE grid_cap_notifications (LIKE structs.grid INCLUDING ALL);
CREATE TRIGGER notify AFTER INSERT OR UPDATE ON grid_cap_notifications
FOR EACH ROW EXECUTE FUNCTION structs.grid_notify();`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, `INSERT INTO grid_cap_notifications(id,attribute_type,object_type,object_id,val)
VALUES('15-4-999823','connectionCapacityMaximum','substation','4-999823',18446744073709551615)`)
	if err != nil {
		t.Fatal(err)
	}
	n, err := conn.WaitForNotification(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(n.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"category": `"connectionCapacityMaximum"`, "value_p": "18446744073709551615", "value": "18446744073709551"} {
		if string(payload[key]) != want {
			t.Fatalf("%s=%s want=%s", key, payload[key], want)
		}
	}
	if _, err := conn.Exec(ctx, `UPDATE grid_cap_notifications SET val=0`); err != nil {
		t.Fatal(err)
	}
	n, err = conn.WaitForNotification(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(n.Payload), &payload); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"value_p": "0", "value": "0", "value_old_p": "18446744073709551615", "value_old": "18446744073709551"} {
		if string(payload[key]) != want {
			t.Fatalf("%s=%s want=%s", key, payload[key], want)
		}
	}
}
