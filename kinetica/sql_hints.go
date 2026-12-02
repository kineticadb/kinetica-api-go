package kinetica

import (
	"strconv"
	"strings"
)

// SQLHints holds Kinetica's SQL hints, to be written into a statement as an
// inline comment (/* KI_HINT_... */) or sent as /execute/sql options.
//
// Each hint is unset until its setter is called; only the hints set are
// written or sent. The setters return the hints, so that they chain:
//
//	hints := kinetica.NewSQLHints().
//		SetUpdateOnExistingPK(true).
//		SetDistributedOperations(true)
//	sql := "INSERT INTO t " + hints.ToInlineHint() + " (id, name) VALUES (1, 'a')"
//	options := hints.ToOptionsMap()
//
// A nil *SQLHints reads as hints with none set. SQLHints is not safe for
// concurrent use while it is being changed.
type SQLHints struct {
	updateOnExistingPK     *bool
	ignoreExistingPK       *bool
	batchSize              *int
	distributedOperations  *bool
	distributedJoins       *bool
	costBasedOptimization  *bool
	ruleBasedOptimization  *bool
	parallelExecution      *bool
	planCache              *bool
	resultsCaching         *bool
	lateMaterialization    *bool
	ssqOptimization        *bool
	preserveDictEncoding   *bool
	ttl                    *int32
	pagingTable            *string
	pagingTableTTL         *int32
	prepareMode            *bool
	queryParameters        *string
	validateChangeColumn   *bool
	useApproxCountDistinct *bool
	customInlineHints      []string
}

// NewSQLHints returns hints with none set.
func NewSQLHints() *SQLHints {
	return &SQLHints{}
}

// SetUpdateOnExistingPK sets update_on_existing_pk
// (KI_HINT_UPDATE_ON_EXISTING_PK): when true, a record whose primary key
// matches an existing record's replaces it (an upsert). Tables without a
// primary key ignore it.
func (h *SQLHints) SetUpdateOnExistingPK(value bool) *SQLHints {
	h.updateOnExistingPK = &value
	return h
}

// SetIgnoreExistingPK sets ignore_existing_pk (KI_HINT_IGNORE_EXISTING_PK):
// when true, a record whose primary key matches an existing record's is
// dropped without an error. It applies only when update_on_existing_pk is
// false.
func (h *SQLHints) SetIgnoreExistingPK(value bool) *SQLHints {
	h.ignoreExistingPK = &value
	return h
}

// SetBatchSize sets the batch size of bulk INSERTs (KI_HINT_BATCH_SIZE): the
// number of records the server sends in each batch while ingesting.
func (h *SQLHints) SetBatchSize(size int) *SQLHints {
	h.batchSize = &size
	return h
}

// SetDistributedOperations sets distributed_operations: when true, the query
// may use distributed operations.
func (h *SQLHints) SetDistributedOperations(value bool) *SQLHints {
	h.distributedOperations = &value
	return h
}

// SetDistributedJoins sets distributed_joins: when true, the query may use
// distributed joins.
func (h *SQLHints) SetDistributedJoins(value bool) *SQLHints {
	h.distributedJoins = &value
	return h
}

// SetCostBasedOptimization sets cost_based_optimization: when false, the
// query is not optimized by cost.
func (h *SQLHints) SetCostBasedOptimization(value bool) *SQLHints {
	h.costBasedOptimization = &value
	return h
}

// SetRuleBasedOptimization sets rule_based_optimization: when false, the
// query is not rewritten by rules.
func (h *SQLHints) SetRuleBasedOptimization(value bool) *SQLHints {
	h.ruleBasedOptimization = &value
	return h
}

// SetParallelExecution sets parallel_execution: when false, the steps of the
// query are not run in parallel.
func (h *SQLHints) SetParallelExecution(value bool) *SQLHints {
	h.parallelExecution = &value
	return h
}

// SetPlanCache sets plan_cache: when false, the query's plan is not cached.
func (h *SQLHints) SetPlanCache(value bool) *SQLHints {
	h.planCache = &value
	return h
}

// SetResultsCaching sets results_caching: when false, the query's results
// are not cached.
func (h *SQLHints) SetResultsCaching(value bool) *SQLHints {
	h.resultsCaching = &value
	return h
}

// SetLateMaterialization sets late_materialization: when true, the results
// of joins and filters are always materialized late.
func (h *SQLHints) SetLateMaterialization(value bool) *SQLHints {
	h.lateMaterialization = &value
	return h
}

// SetSSQOptimization sets ssq_optimization: when false, scalar subqueries
// are translated into joins.
func (h *SQLHints) SetSSQOptimization(value bool) *SQLHints {
	h.ssqOptimization = &value
	return h
}

// SetPreserveDictEncoding sets preserve_dict_encoding: when true, columns
// dict-encoded in the source table are dict-encoded in the result table.
func (h *SQLHints) SetPreserveDictEncoding(value bool) *SQLHints {
	h.preserveDictEncoding = &value
	return h
}

// SetTTL sets ttl, the time-to-live in minutes of the query's intermediate
// result tables; -1 means none.
func (h *SQLHints) SetTTL(minutes int32) *SQLHints {
	h.ttl = &minutes
	return h
}

// SetPagingTable sets paging_table, the name of the table to hold the
// query's results between pages.
func (h *SQLHints) SetPagingTable(tableName string) *SQLHints {
	h.pagingTable = &tableName
	return h
}

// SetPagingTableTTL sets paging_table_ttl, the time-to-live in minutes of
// the paging table; -1 means none. Setting it also makes a paging table.
func (h *SQLHints) SetPagingTableTTL(minutes int32) *SQLHints {
	h.pagingTableTTL = &minutes
	return h
}

// SetPrepareMode sets prepare_mode: when true, the query is compiled into a
// plan and cached, but not run.
func (h *SQLHints) SetPrepareMode(value bool) *SQLHints {
	h.prepareMode = &value
	return h
}

// SetQueryParameters sets query_parameters, the parameters of the statement
// as a JSON array (or an array of arrays, for several rows).
func (h *SQLHints) SetQueryParameters(json string) *SQLHints {
	h.queryParameters = &json
	return h
}

// SetValidateChangeColumn sets validate_change_column: when true, an ALTER
// TABLE that changes a column checks every value first.
func (h *SQLHints) SetValidateChangeColumn(value bool) *SQLHints {
	h.validateChangeColumn = &value
	return h
}

// SetUseApproxCountDistinct sets use_approx_count_distinct: when true,
// COUNT_DISTINCT is computed as the faster, approximate
// APPROXIMATE_COUNT_DISTINCT.
func (h *SQLHints) SetUseApproxCountDistinct(value bool) *SQLHints {
	h.useApproxCountDistinct = &value
	return h
}

// AddCustomHint adds a hint the setters do not cover, such as
// KI_HINT_GROUP_BY_PK or KI_HINT_INDEX(column), to the inline comment.
// Custom hints are never sent as options.
func (h *SQLHints) AddCustomHint(hint string) *SQLHints {
	h.customInlineHints = append(h.customInlineHints, hint)
	return h
}

// ToInlineHint returns the hints that can be written into a statement, as a
// comment: KI_HINT_UPDATE_ON_EXISTING_PK and KI_HINT_IGNORE_EXISTING_PK when
// set to true, KI_HINT_BATCH_SIZE(n) when set, then the custom hints in the
// order they were added, as "/* hint, hint */". It returns "" when there are
// none.
func (h *SQLHints) ToInlineHint() string {
	if h == nil {
		return ""
	}
	var hints []string
	if h.updateOnExistingPK != nil && *h.updateOnExistingPK {
		hints = append(hints, "KI_HINT_UPDATE_ON_EXISTING_PK")
	}
	if h.ignoreExistingPK != nil && *h.ignoreExistingPK {
		hints = append(hints, "KI_HINT_IGNORE_EXISTING_PK")
	}
	if h.batchSize != nil {
		hints = append(hints, "KI_HINT_BATCH_SIZE("+strconv.Itoa(*h.batchSize)+")")
	}
	hints = append(hints, h.customInlineHints...)
	if len(hints) == 0 {
		return ""
	}
	return "/* " + strings.Join(hints, ", ") + " */"
}

// ToOptionsMap returns the hints set, other than the custom ones, as
// /execute/sql options: each under its option name, booleans as "true" or
// "false" and numbers in decimal.
func (h *SQLHints) ToOptionsMap() map[string]string {
	options := make(map[string]string)
	if h == nil {
		return options
	}
	putBool := func(key string, value *bool) {
		if value != nil {
			options[key] = strconv.FormatBool(*value)
		}
	}
	putInt32 := func(key string, value *int32) {
		if value != nil {
			options[key] = strconv.FormatInt(int64(*value), 10)
		}
	}
	putString := func(key string, value *string) {
		if value != nil {
			options[key] = *value
		}
	}
	putBool("update_on_existing_pk", h.updateOnExistingPK)
	putBool("ignore_existing_pk", h.ignoreExistingPK)
	if h.batchSize != nil {
		options["batch_size"] = strconv.Itoa(*h.batchSize)
	}
	putBool("distributed_operations", h.distributedOperations)
	putBool("distributed_joins", h.distributedJoins)
	putBool("cost_based_optimization", h.costBasedOptimization)
	putBool("rule_based_optimization", h.ruleBasedOptimization)
	putBool("parallel_execution", h.parallelExecution)
	putBool("plan_cache", h.planCache)
	putBool("results_caching", h.resultsCaching)
	putBool("late_materialization", h.lateMaterialization)
	putBool("ssq_optimization", h.ssqOptimization)
	putBool("preserve_dict_encoding", h.preserveDictEncoding)
	putInt32("ttl", h.ttl)
	putString("paging_table", h.pagingTable)
	putInt32("paging_table_ttl", h.pagingTableTTL)
	putBool("prepare_mode", h.prepareMode)
	putString("query_parameters", h.queryParameters)
	putBool("validate_change_column", h.validateChangeColumn)
	putBool("use_approx_count_distinct", h.useApproxCountDistinct)
	return options
}

// MergeInto adds the options ToOptionsMap returns to options, replacing any
// already there. options must not be nil unless the hints are empty.
func (h *SQLHints) MergeInto(options map[string]string) {
	for key, value := range h.ToOptionsMap() {
		options[key] = value
	}
}

// IsEmpty reports whether no hint is set, custom ones included.
func (h *SQLHints) IsEmpty() bool {
	if h == nil {
		return true
	}
	return h.updateOnExistingPK == nil &&
		h.ignoreExistingPK == nil &&
		h.batchSize == nil &&
		h.distributedOperations == nil &&
		h.distributedJoins == nil &&
		h.costBasedOptimization == nil &&
		h.ruleBasedOptimization == nil &&
		h.parallelExecution == nil &&
		h.planCache == nil &&
		h.resultsCaching == nil &&
		h.lateMaterialization == nil &&
		h.ssqOptimization == nil &&
		h.preserveDictEncoding == nil &&
		h.ttl == nil &&
		h.pagingTable == nil &&
		h.pagingTableTTL == nil &&
		h.prepareMode == nil &&
		h.queryParameters == nil &&
		h.validateChangeColumn == nil &&
		h.useApproxCountDistinct == nil &&
		len(h.customInlineHints) == 0
}

// BatchSize returns the batch size hint, and whether it is set.
func (h *SQLHints) BatchSize() (int, bool) {
	if h == nil || h.batchSize == nil {
		return 0, false
	}
	return *h.batchSize, true
}

// UpdateOnExistingPK returns the update_on_existing_pk hint, and whether it
// is set.
func (h *SQLHints) UpdateOnExistingPK() (bool, bool) {
	if h == nil || h.updateOnExistingPK == nil {
		return false, false
	}
	return *h.updateOnExistingPK, true
}

// IgnoreExistingPK returns the ignore_existing_pk hint, and whether it is
// set.
func (h *SQLHints) IgnoreExistingPK() (bool, bool) {
	if h == nil || h.ignoreExistingPK == nil {
		return false, false
	}
	return *h.ignoreExistingPK, true
}

// Clone returns a copy of the hints that later changes to either do not
// affect. The copy of nil hints is empty hints.
func (h *SQLHints) Clone() *SQLHints {
	if h == nil {
		return NewSQLHints()
	}
	// The setters replace a hint's pointer rather than write through it, so
	// the copy may share them.
	clone := *h
	clone.customInlineHints = append([]string(nil), h.customInlineHints...)
	return &clone
}
