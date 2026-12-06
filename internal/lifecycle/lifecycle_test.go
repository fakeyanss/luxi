package lifecycle

import (
	"strings"
	"testing"
)

func TestDecodeS3FullRule(t *testing.T) {
	doc := `<LifecycleConfiguration>
  <Rule>
    <ID>r1</ID>
    <Filter><And><Prefix>logs/</Prefix><Tag><Key>team</Key><Value>data</Value></Tag></And></Filter>
    <Status>Enabled</Status>
    <Expiration><Days>30</Days></Expiration>
    <Transition><Date>2027-01-01T00:00:00.000Z</Date><StorageClass>GLACIER</StorageClass></Transition>
    <NoncurrentVersionExpiration><NoncurrentDays>5</NoncurrentDays></NoncurrentVersionExpiration>
    <AbortIncompleteMultipartUpload><DaysAfterInitiation>2</DaysAfterInitiation></AbortIncompleteMultipartUpload>
  </Rule>
</LifecycleConfiguration>`
	p, err := DecodeS3([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Rules) != 1 {
		t.Fatalf("rules = %d", len(p.Rules))
	}
	r := p.Rules[0]
	if r.ID != "r1" || r.Status != "Enabled" || r.Filter.Prefix != "logs/" {
		t.Fatalf("unexpected rule: %+v", r)
	}
	if len(r.Filter.Tags) != 1 || r.Filter.Tags[0].Key != "team" {
		t.Fatalf("tags were not read: %+v", r.Filter.Tags)
	}
	if r.Expiration == nil || r.Expiration.Days == nil || *r.Expiration.Days != 30 {
		t.Fatalf("expiration was not read: %+v", r.Expiration)
	}
	if len(r.Transitions) != 1 || r.Transitions[0].StorageClass != "GLACIER" {
		t.Fatalf("transition was not read: %+v", r.Transitions)
	}
	if r.NoncurrentExpiration == nil || r.NoncurrentExpiration.Days != 5 {
		t.Fatalf("noncurrent expiration was not read: %+v", r.NoncurrentExpiration)
	}
	if r.AbortIncompleteMultipart == nil || r.AbortIncompleteMultipart.Days != 2 {
		t.Fatalf("abort rule was not read: %+v", r.AbortIncompleteMultipart)
	}
}

func TestDecodeS3RejectsUnknownElement(t *testing.T) {
	doc := `<LifecycleConfiguration><Rule><ID>r1</ID><Status>Enabled</Status>
  <Expiration><Days>1</Days></Expiration><FutureAction><Days>1</Days></FutureAction></Rule></LifecycleConfiguration>`
	_, err := DecodeS3([]byte(doc))
	if !IsUnsupported(err) {
		t.Fatalf("want an unsupported error, got %v", err)
	}
	if !strings.Contains(err.Error(), "FutureAction") {
		t.Fatalf("the error should name the element: %v", err)
	}
}

func TestEncodeS3RoundTrip(t *testing.T) {
	days := 30
	p := &Policy{Rules: []Rule{{
		ID:     "r1",
		Status: "Enabled",
		Filter: Filter{Prefix: "logs/"},
		Expiration: &Expiration{
			Days: &days,
		},
	}}}
	data := EncodeS3(p)
	if !strings.Contains(string(data), "<Days>30</Days>") || !strings.Contains(string(data), "<Prefix>logs/</Prefix>") {
		t.Fatalf("unexpected document: %s", data)
	}
	back, err := DecodeS3(data)
	if err != nil {
		t.Fatal(err)
	}
	if back.Rules[0].Expiration.Days == nil || *back.Rules[0].Expiration.Days != 30 {
		t.Fatalf("round trip lost the day count: %+v", back.Rules[0])
	}
}
