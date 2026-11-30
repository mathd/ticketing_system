package store

import "github.com/google/uuid"

// Shared pairwise precedence for price rules, fee rules and split schedules
// (ADR-046 §7, TKT-617 amendment).
//
// Only the comparison of two candidates and the reason a candidate lost are
// shared. Each selector keeps its own arity and eligibility: SelectPricingRule
// picks one rule or the base price, SelectFeeRules picks at most one rule per
// fee code, and SelectSplitSchedule picks one schedule or an unsplit reason.
// Each selector also keeps its own channel filter, window reasons, forced
// partition and provenance. SelectPricingRule and SelectFeeRules also own
// their duplicate-id guards and currency checks. SelectSplitSchedule has
// neither: a split schedule has no currency, and its duplicate-id guard is
// deferred (see the comment in SelectSplitSchedule and ADR-046 §7, TKT-617
// amendment).

// ruleRank is the part of a candidate that decides precedence. Each selector
// projects its own rule type into it at the call site.
type ruleRank struct {
	scope ScopeLevel
	// channelSpecific is true for a rule on an exact channel. That is the
	// NARROWER statement, in the same direction as scopeRank. The forced
	// partition inverts the preference, not this meaning.
	channelSpecific bool
	priority        int32
	id              uuid.UUID
	forced          bool
}

func priceRuleRank(r PriceRule) ruleRank {
	return ruleRank{scope: r.ScopeLevel, channelSpecific: r.ChannelCode != nil,
		priority: r.Priority, id: r.ID, forced: r.ForceAncestorOverride}
}

func feeRuleRank(r FeeRule) ruleRank {
	return ruleRank{scope: r.ScopeLevel, channelSpecific: r.ChannelCode != nil,
		priority: r.Priority, id: r.ID, forced: r.ForceAncestorOverride}
}

func splitScheduleRank(s SplitSchedule) ruleRank {
	return ruleRank{scope: s.ScopeLevel, channelSpecific: s.ChannelCode != nil,
		priority: s.Priority, id: s.ID, forced: s.ForceAncestorOverride}
}

// ruleBeats reports whether challenger should displace best. Both come from
// the competition the selector chose: the forced rules if any eligible rule is
// forced (inverted), otherwise every eligible rule.
//
// The order is scope, then channel specificity, then descending priority, then
// ascending id string. Outside the forced partition the narrower rule wins on
// each specificity axis. Under the forced partition BOTH specificity axes
// invert, scope level and channel: a forced rule is a house floor that refuses
// to be undercut, so the BROADEST such statement binds, and a channel-agnostic
// rule is the broader statement. Left undefined, this case would fall through
// to priority and be decided by accident, on a money path.
//
// Channel sits BELOW scope and ABOVE priority (ADR-046 §4, applied to prices
// by TKT-237). A channel rule wins even when the agnostic rule has a higher
// priority, because priority separates rules of equal specificity and a
// channel rule is not of equal specificity. A BROADER exact-channel rule still
// loses to a NARROWER agnostic one, because scope is compared first.
//
// The id tie-break has no meaning of its own. Operators state intent through
// priority. The id only stops row order, a timestamp or a query plan from
// deciding the answer. (created_at would be the wrong tie-break: two rules
// inserted in one transaction share now().)
func ruleBeats(challenger, best ruleRank, inverted bool) bool {
	cr, br := scopeRank[challenger.scope], scopeRank[best.scope]
	if cr != br {
		if inverted {
			return cr > br
		}
		return cr < br
	}
	if challenger.channelSpecific != best.channelSpecific {
		if inverted {
			return !challenger.channelSpecific
		}
		return challenger.channelSpecific
	}
	if challenger.priority != best.priority {
		return challenger.priority > best.priority
	}
	return challenger.id.String() < best.id.String()
}

// ruleLossReason maps a loser to its closed-enum reason (ADR-036 §5). The
// loser can be an unforced rule that the forced partition excluded from the
// competition. Window reasons are not here: each selector assigns them before
// ranking.
//
// The three forced-related reasons partition on (was the loser forced?) then
// (is the winner BROADER in the ADR-036 §1 order?). "Broader" means position in
// that order, NOT graph ancestry. Event and venue are incomparable in the
// schema, so an ancestry test would leave the commonest case, a forced venue
// rule beating an ordinary event rule, with no reason at all.
func ruleLossReason(loser, winner ruleRank) string {
	if winner.forced && !loser.forced {
		if scopeRank[winner.scope] > scopeRank[loser.scope] {
			return ReasonForcedBroaderScope
		}
		return ReasonExcludedByForcedRule
	}
	if scopeRank[loser.scope] != scopeRank[winner.scope] {
		if winner.forced {
			return ReasonLowerForcedScope
		}
		return ReasonLessSpecific
	}
	// Channel specificity, below scope and above priority.
	//
	// This reason is emitted ONLY for a rule that was channel-ELIGIBLE and lost
	// on specificity: a channel-agnostic rule beaten by an exact-channel rule at
	// the same scope, or, under a forced partition, the reverse. A rule that
	// belongs to a DIFFERENT channel never reaches here. It is filtered out as
	// ineligible and is absent from provenance, so it has no reason.
	//
	// Declaring this enum member and never emitting it would be harmless.
	// Emitting it without declaring it fails a public money read under
	// ADR-028's fail-closed response validation, and
	// TestPriceLossReasonEnumMatchesTheContract is what stops that.
	if loser.channelSpecific != winner.channelSpecific {
		return ReasonLessChannelSpecific
	}
	if loser.priority != winner.priority {
		return ReasonLowerPriority
	}
	return ReasonStableIDTiebreak
}
