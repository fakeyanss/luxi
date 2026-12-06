package tos

import (
	"time"

	"github.com/volcengine/ve-tos-golang-sdk/v2/tos"
	"github.com/volcengine/ve-tos-golang-sdk/v2/tos/enum"

	"github.com/fakeyanss/luxi/internal/lifecycle"
)

// TOS stores the same rule set as S3 but serialized as JSON, with the S3 element
// names kept as JSON keys. The conversion is therefore a field mapping; anything
// TOS cannot express is refused so a rule never silently loses a clause.

var tosStorageClass = map[string]enum.StorageClassType{
	"STANDARD_IA":         enum.StorageClassIa,
	"ONEZONE_IA":          enum.StorageClassIa,
	"INTELLIGENT_TIERING": enum.StorageClassIntelligentTiering,
	"GLACIER_IR":          enum.StorageClassArchiveFr,
	"GLACIER":             enum.StorageClassArchive,
	"DEEP_ARCHIVE":        enum.StorageClassDeepColdArchive,
}

var s3StorageClass = map[enum.StorageClassType]string{
	enum.StorageClassIa:                 "STANDARD_IA",
	enum.StorageClassIntelligentTiering: "INTELLIGENT_TIERING",
	enum.StorageClassArchiveFr:          "GLACIER_IR",
	enum.StorageClassArchive:            "GLACIER",
	enum.StorageClassDeepColdArchive:    "DEEP_ARCHIVE",
}

func encodeTOS(p *lifecycle.Policy) ([]tos.LifecycleRule, error) {
	rules := make([]tos.LifecycleRule, 0, len(p.Rules))
	for _, rule := range p.Rules {
		if rule.Filter.MinSize != nil || rule.Filter.MaxSize != nil {
			return nil, &lifecycle.UnsupportedError{Element: "Filter/ObjectSize"}
		}
		out := tos.LifecycleRule{
			ID:     rule.ID,
			Prefix: rule.Filter.Prefix,
			Status: enum.StatusDisabled,
		}
		if rule.Status == "Enabled" {
			out.Status = enum.StatusEnabled
		}
		for _, tag := range rule.Filter.Tags {
			out.Tag = append(out.Tag, tos.Tag{Key: tag.Key, Value: tag.Value})
		}
		if rulesExpiration := rule.Expiration; rulesExpiration != nil {
			if rulesExpiration.ExpiredObjectDeleteMarker {
				return nil, &lifecycle.UnsupportedError{Element: "Expiration/ExpiredObjectDeleteMarker"}
			}
			exp := &tos.Expiration{}
			if rulesExpiration.Days != nil {
				exp.Days = *rulesExpiration.Days
			}
			if rulesExpiration.Date != "" {
				date, err := time.Parse(time.RFC3339, rulesExpiration.Date)
				if err != nil {
					return nil, &lifecycle.UnsupportedError{Element: "Expiration/Date " + rulesExpiration.Date}
				}
				exp.Date = date
			}
			out.Expiration = exp
		}
		for _, transition := range rule.Transitions {
			class, ok := tosStorageClass[transition.StorageClass]
			if !ok {
				return nil, &lifecycle.UnsupportedError{Element: "Transition/StorageClass " + transition.StorageClass}
			}
			item := tos.Transition{StorageClass: class}
			item.Days = deref(transition.Days)
			if transition.Date != "" {
				date, err := time.Parse(time.RFC3339, transition.Date)
				if err != nil {
					return nil, &lifecycle.UnsupportedError{Element: "Transition/Date " + transition.Date}
				}
				item.Date = date
			}
			out.Transitions = append(out.Transitions, item)
		}
		if noncurrent := rule.NoncurrentExpiration; noncurrent != nil {
			out.NoCurrentVersionExpiration = &tos.NoCurrentVersionExpiration{NoCurrentDays: noncurrent.Days}
		}
		if abort := rule.AbortIncompleteMultipart; abort != nil {
			out.AbortInCompleteMultipartUpload = &tos.AbortInCompleteMultipartUpload{DaysAfterInitiation: abort.Days}
		}
		rules = append(rules, out)
	}
	return rules, nil
}

func decodeTOS(rules []tos.LifecycleRule) (*lifecycle.Policy, error) {
	p := &lifecycle.Policy{}
	for _, rule := range rules {
		if len(rule.AccessTimeTransitions) > 0 || len(rule.NonCurrentVersionAccessTimeTransitions) > 0 {
			return nil, &lifecycle.UnsupportedError{Element: "access time transition"}
		}
		if rule.Filter != nil {
			return nil, &lifecycle.UnsupportedError{Element: "Filter/ObjectSize"}
		}
		out := lifecycle.Rule{
			ID:     rule.ID,
			Status: "Disabled",
			Filter: lifecycle.Filter{Prefix: rule.Prefix},
		}
		if rule.Status == enum.StatusEnabled {
			out.Status = "Enabled"
		}
		for _, tag := range rule.Tag {
			out.Filter.Tags = append(out.Filter.Tags, lifecycle.Tag{Key: tag.Key, Value: tag.Value})
		}
		if exp := rule.Expiration; exp != nil {
			out.Expiration = &lifecycle.Expiration{}
			if exp.Days > 0 {
				days := exp.Days
				out.Expiration.Days = &days
			}
			if !exp.Date.IsZero() {
				out.Expiration.Date = exp.Date.UTC().Format("2006-01-02T15:04:05.000Z")
			}
		}
		for _, transition := range rule.Transitions {
			class, ok := s3StorageClass[transition.StorageClass]
			if !ok {
				return nil, &lifecycle.UnsupportedError{Element: "Transition/StorageClass " + string(transition.StorageClass)}
			}
			item := lifecycle.Transition{StorageClass: class}
			if transition.Days > 0 {
				days := transition.Days
				item.Days = &days
			}
			if !transition.Date.IsZero() {
				item.Date = transition.Date.UTC().Format("2006-01-02T15:04:05.000Z")
			}
			out.Transitions = append(out.Transitions, item)
		}
		if noncurrent := rule.NoCurrentVersionExpiration; noncurrent != nil {
			out.NoncurrentExpiration = &lifecycle.NoncurrentExpiration{Days: noncurrent.NoCurrentDays}
		}
		if abort := rule.AbortInCompleteMultipartUpload; abort != nil {
			out.AbortIncompleteMultipart = &lifecycle.AbortIncompleteMultipart{Days: abort.DaysAfterInitiation}
		}
		p.Rules = append(p.Rules, out)
	}
	return p, nil
}

func deref(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}
