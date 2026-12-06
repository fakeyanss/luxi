package bos

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fakeyanss/luxi/internal/lifecycle"
)

// BOS keeps lifecycle rules in a JSON document whose rule has exactly one
// action and whose condition can only be a time comparison. The conversion
// below therefore splits a multi-action S3 rule into several BOS rules and turns
// the S3 day offsets into BOS's relative form "$(lastModified)+PnD".

const bosRelativePrefix = "$(lastModified)+P"

type bosPolicy struct {
	Rules []bosRule `json:"rule"`
}

type bosRule struct {
	ID        string       `json:"id"`
	Status    string       `json:"status"`
	Resource  []string     `json:"resource"`
	Condition bosCondition `json:"condition"`
	Action    bosAction    `json:"action"`
}

type bosCondition struct {
	Time bosTime `json:"time"`
}

type bosTime struct {
	DateGreaterThan string `json:"dateGreaterThan"`
}

type bosAction struct {
	Name         string `json:"name"`
	StorageClass string `json:"storageClass,omitempty"`
}

// S3 storage classes that have a distinct BOS counterpart. Anything else is
// refused rather than silently downgraded to a warmer tier.
var bosStorageClass = map[string]string{
	"STANDARD_IA": "STANDARD_IA",
	"GLACIER_IR":  "COLD",
	"GLACIER":     "ARCHIVE",
}

var s3StorageClass = map[string]string{
	"STANDARD_IA": "STANDARD_IA",
	"COLD":        "GLACIER_IR",
	"ARCHIVE":     "GLACIER",
}

func encodeBOS(p *lifecycle.Policy, bucket string) ([]byte, error) {
	out := bosPolicy{Rules: []bosRule{}}
	for _, rule := range p.Rules {
		resource, err := bosResource(bucket, rule.Filter.Prefix)
		if err != nil {
			return nil, err
		}
		if len(rule.Filter.Tags) > 0 || rule.Filter.MinSize != nil || rule.Filter.MaxSize != nil {
			return nil, &lifecycle.UnsupportedError{Element: "Filter/Tag or ObjectSize"}
		}
		if rule.Expiration != nil && rule.Expiration.ExpiredObjectDeleteMarker {
			return nil, &lifecycle.UnsupportedError{Element: "Expiration/ExpiredObjectDeleteMarker"}
		}
		if rule.NoncurrentExpiration != nil {
			return nil, &lifecycle.UnsupportedError{Element: "NoncurrentVersionExpiration"}
		}
		if len(rule.Transitions) > 1 {
			// BOS allows one rule per resource and action, so two transitions on
			// the same prefix cannot both be stored.
			return nil, &lifecycle.UnsupportedError{Element: "Transition (more than one per rule)"}
		}

		status := "disabled"
		if strings.EqualFold(rule.Status, "Enabled") {
			status = "enabled"
		}

		if exp := rule.Expiration; exp != nil {
			when, err := bosTimeValue(exp.Days, exp.Date)
			if err != nil {
				return nil, err
			}
			out.Rules = append(out.Rules, bosRule{
				ID:        rule.ID,
				Status:    status,
				Resource:  []string{resource},
				Condition: bosCondition{Time: bosTime{DateGreaterThan: when}},
				Action:    bosAction{Name: "DeleteObject"},
			})
		}
		for _, tr := range rule.Transitions {
			class, ok := bosStorageClass[tr.StorageClass]
			if !ok {
				return nil, &lifecycle.UnsupportedError{Element: "Transition/StorageClass " + tr.StorageClass}
			}
			when, err := bosTimeValue(tr.Days, tr.Date)
			if err != nil {
				return nil, err
			}
			out.Rules = append(out.Rules, bosRule{
				ID:        rule.ID,
				Status:    status,
				Resource:  []string{resource},
				Condition: bosCondition{Time: bosTime{DateGreaterThan: when}},
				Action:    bosAction{Name: "Transition", StorageClass: class},
			})
		}
		if abort := rule.AbortIncompleteMultipart; abort != nil {
			when, err := bosTimeValue(&abort.Days, "")
			if err != nil {
				return nil, err
			}
			out.Rules = append(out.Rules, bosRule{
				ID:        rule.ID,
				Status:    status,
				Resource:  []string{resource},
				Condition: bosCondition{Time: bosTime{DateGreaterThan: when}},
				Action:    bosAction{Name: "AbortMultipartUpload"},
			})
		}
	}
	return json.Marshal(out)
}

func decodeBOS(bucket string, data []byte) (*lifecycle.Policy, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var doc bosPolicy
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("invalid BOS lifecycle document: %w", err)
	}
	p := &lifecycle.Policy{}
	for _, rule := range doc.Rules {
		prefix, err := s3Prefix(bucket, rule.Resource)
		if err != nil {
			return nil, err
		}
		days, date, err := s3TimeValue(rule.Condition.Time.DateGreaterThan)
		if err != nil {
			return nil, err
		}
		r := lifecycle.Rule{
			ID:     rule.ID,
			Status: "Disabled",
			Filter: lifecycle.Filter{Prefix: prefix},
		}
		if rule.Status == "enabled" {
			r.Status = "Enabled"
		}
		switch rule.Action.Name {
		case "DeleteObject":
			r.Expiration = &lifecycle.Expiration{Days: days, Date: date}
		case "Transition":
			class, ok := s3StorageClass[rule.Action.StorageClass]
			if !ok {
				return nil, &lifecycle.UnsupportedError{Element: "action.storageClass " + rule.Action.StorageClass}
			}
			r.Transitions = []lifecycle.Transition{{Days: days, Date: date, StorageClass: class}}
		case "AbortMultipartUpload":
			d := 0
			if days != nil {
				d = *days
			}
			r.AbortIncompleteMultipart = &lifecycle.AbortIncompleteMultipart{Days: d}
		default:
			return nil, &lifecycle.UnsupportedError{Element: "action " + rule.Action.Name}
		}
		p.Rules = append(p.Rules, r)
	}
	return p, nil
}

func bosResource(bucket, prefix string) (string, error) {
	if strings.ContainsAny(prefix, "*?") {
		// BOS matches resources with a glob, so a prefix that already contains
		// wildcards would silently widen the rule.
		return "", &lifecycle.UnsupportedError{Element: "Filter/Prefix with a wildcard"}
	}
	return bucket + "/" + prefix + "*", nil
}

func s3Prefix(bucket string, resource []string) (string, error) {
	if len(resource) != 1 {
		return "", &lifecycle.UnsupportedError{Element: "rule.resource with several entries"}
	}
	value := resource[0]
	head := bucket + "/"
	if !strings.HasPrefix(value, head) || !strings.HasSuffix(value, "*") {
		return "", &lifecycle.UnsupportedError{Element: "rule.resource " + value}
	}
	prefix := strings.TrimSuffix(strings.TrimPrefix(value, head), "*")
	if strings.ContainsAny(prefix, "*?") {
		return "", &lifecycle.UnsupportedError{Element: "rule.resource " + value}
	}
	return prefix, nil
}

// bosTimeValue converts an S3 day offset or date into a BOS dateGreaterThan.
func bosTimeValue(days *int, date string) (string, error) {
	if days != nil {
		return bosRelativePrefix + strconv.Itoa(*days) + "D", nil
	}
	if date == "" {
		return "", fmt.Errorf("lifecycle rule has neither Days nor Date")
	}
	t, err := time.Parse(time.RFC3339, date)
	if err != nil {
		return "", fmt.Errorf("invalid lifecycle date %q", date)
	}
	if t.UTC().Hour() != 0 || t.UTC().Minute() != 0 || t.UTC().Second() != 0 {
		// BOS only accepts midnight UTC dates.
		return "", &lifecycle.UnsupportedError{Element: "Date that is not midnight UTC"}
	}
	return t.UTC().Format("2006-01-02T15:04:05Z"), nil
}

func s3TimeValue(expr string) (*int, string, error) {
	if strings.HasPrefix(expr, bosRelativePrefix) && strings.HasSuffix(expr, "D") {
		raw := strings.TrimSuffix(strings.TrimPrefix(expr, bosRelativePrefix), "D")
		days, err := strconv.Atoi(raw)
		if err != nil {
			return nil, "", &lifecycle.UnsupportedError{Element: "condition.time " + expr}
		}
		return &days, "", nil
	}
	t, err := time.Parse(time.RFC3339, expr)
	if err != nil {
		return nil, "", &lifecycle.UnsupportedError{Element: "condition.time " + expr}
	}
	return nil, t.UTC().Format("2006-01-02T15:04:05.000Z"), nil
}
