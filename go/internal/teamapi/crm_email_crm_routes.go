package teamapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
)

// CRM team routes (route-crm.ts): POST-only, Admin on every
// route (the dispatcher enforces Route.Admin), body parsed
// with the ipc-crm guards (parseCrm*), CrmError missing ->
// 404, refused -> 400. The actor is the requesting person
// member. Deferred: source-connect / source-disconnect /
// source-sync are registered with a nil handler in
// crm_email.go (Stripe producer absent).

type crmCustomerInput struct {
	Name         string
	Text         map[string]string // present optional text fields (name excluded)
	StatusID     *string
	OwnerAgentID *string
	Method       *string
	Currency     string
	TagIDs       []string
}

type crmCustomerPatch struct {
	Text         map[string]string
	StatusID     string
	StatusSet    bool
	OwnerSet     bool
	OwnerAgentID *string
	MethodSet    bool
	Method       *string
	Currency     string
	CurrencySet  bool
}

type crmPlanInput struct {
	CustomerID  string
	Name        string
	AmountMinor int64
	Every       string
	StartsOn    string
}

type crmPlanPatch struct {
	Name        *string
	AmountMinor *int64
	Every       *string
}

type crmPaymentInput struct {
	CustomerID  string
	Label       string
	AmountMinor int64
	DueOn       string
	Method      *string
	MethodSet   bool
	PaidAt      *string
}

type crmPaymentPatch struct {
	Label       *string
	AmountMinor *int64
	DueOn       *string
	Method      *string
	MethodSet   bool
}

type crmSplitPart struct {
	AmountMinor int64
	DueOn       string
}

// crmChange is the decoded CrmChange / CrmProposedChange union
// (proposed changes carry no BaseRevision).
type crmChange struct {
	Kind         string
	Customer     *crmCustomerInput
	CustomerID   string
	Patch        *crmCustomerPatch
	BaseRevision *int64
	TagIDs       []string
	Plan         *crmPlanInput
	PatchPlan    *crmPlanPatch
	PlanID       string
	EndsOn       string
	Payment      *crmPaymentInput
	PatchPayment *crmPaymentPatch
	PaymentID    string
	PaymentIDs   []string
	PaidAt       *string
	Parts        []crmSplitPart
	Label        string
	TagID        string
	StatusID     string
	ReplaceWith  string
	Fields       []string
	AgentIDs     []string
	ProposalID   string
	Approve      bool
}

// --- scalar decoders (each reports failure as ok=false; the
// caller maps it to the route's Bun parse message) ---

func crmDecodeString(raw json.RawMessage) (string, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func crmDecodeBool(raw json.RawMessage) (bool, bool) {
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false, false
	}
	return b, true
}

// crmDecodeSafeInt reads a JSON number that is a safe integer
// (Number.isSafeInteger: |v| < 2^53 in float64 space).
func crmDecodeSafeInt(raw json.RawMessage) (int64, bool) {
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, false
	}
	if f != math.Trunc(f) || math.Abs(f) >= 9007199254740992.0 {
		return 0, false
	}
	return int64(f), true
}

func crmDecodeBounded(raw json.RawMessage, maximum int) (string, bool) {
	s, ok := crmDecodeString(raw)
	if !ok || utf16Len(s) > maximum {
		return "", false
	}
	return s, true
}

func crmDecodeLabel(raw json.RawMessage, maximum int) (string, bool) {
	s, ok := crmDecodeBounded(raw, maximum)
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || trimmed != s {
		return "", false
	}
	return s, true
}

func crmDecodeTextField(field string, raw json.RawMessage) (string, bool) {
	if field == "name" {
		return crmDecodeLabel(raw, crmLimitName)
	}
	maximum := crmLimitText
	if field == "notes" {
		maximum = crmLimitNotes
	}
	return crmDecodeBounded(raw, maximum)
}

func crmDecodeIdentifier(raw json.RawMessage) (string, bool) {
	s, ok := crmDecodeString(raw)
	if !ok || !crmIsIdentifier(s) {
		return "", false
	}
	return s, true
}

// crmDecodeNullable decodes null (value nil, set true) or a
// present value checked by check.
func crmDecodeNullable(raw json.RawMessage, check func(json.RawMessage) (string, bool)) (*string, bool) {
	if string(raw) == "null" {
		return nil, true
	}
	s, ok := check(raw)
	if !ok {
		return nil, false
	}
	return &s, true
}

func crmCheckMethod(raw json.RawMessage) (string, bool) {
	s, ok := crmDecodeString(raw)
	if !ok || !crmIsMethod(s) {
		return "", false
	}
	return s, true
}

func crmCheckTimestamp(raw json.RawMessage) (string, bool) {
	s, ok := crmDecodeString(raw)
	if !ok {
		return "", false
	}
	if _, valid := crmParseTimestamp(s); !valid {
		return "", false
	}
	return s, true
}

func crmCheckDate(raw json.RawMessage) (string, bool) {
	s, ok := crmDecodeString(raw)
	if !ok || !crmIsDate(s) {
		return "", false
	}
	return s, true
}

func crmCheckCurrency(raw json.RawMessage) (string, bool) {
	s, ok := crmDecodeString(raw)
	if !ok || !crmIsCurrency(s) {
		return "", false
	}
	return s, true
}

func crmCheckEnum(raw json.RawMessage, choices ...string) (string, bool) {
	s, ok := crmDecodeString(raw)
	if !ok || !crmOneOf(s, choices...) {
		return "", false
	}
	return s, true
}

// crmDecodeIDList is isIdList: identifiers, unique, capped.
func crmDecodeIDList(raw json.RawMessage, maximum int) ([]string, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil || len(items) > maximum {
		return nil, false
	}
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		id, ok := crmDecodeIdentifier(item)
		if !ok || seen[id] {
			return nil, false
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, true
}

func crmDecodeAmount(raw json.RawMessage) (int64, bool) {
	n, ok := crmDecodeSafeInt(raw)
	if !ok || n < 0 || n > crmLimitAmountMinor {
		return 0, false
	}
	return n, true
}

// crmCustomerFieldsValidate checks the shared optional customer
// fields of an input/patch object (isCustomerFields).
func crmCustomerFieldsValidate(obj map[string]json.RawMessage) bool {
	for _, field := range crmTextFields {
		if raw, ok := obj[field]; ok {
			if _, valid := crmDecodeTextField(field, raw); !valid {
				return false
			}
		}
	}
	if raw, ok := obj["statusId"]; ok {
		if _, valid := crmDecodeIdentifier(raw); !valid {
			return false
		}
	}
	if raw, ok := obj["ownerAgentId"]; ok {
		if _, valid := crmDecodeNullable(raw, crmDecodeIdentifier); !valid {
			return false
		}
	}
	if raw, ok := obj["method"]; ok {
		if _, valid := crmDecodeNullable(raw, crmCheckMethod); !valid {
			return false
		}
	}
	if raw, ok := obj["currency"]; ok {
		if _, valid := crmCheckCurrency(raw); !valid {
			return false
		}
	}
	return true
}

func crmExactKeys(raw json.RawMessage, required, optional []string) (map[string]json.RawMessage, bool) {
	obj, err := decodeTurnBody(raw, required, optional)
	if err != nil {
		return nil, false
	}
	return obj, true
}

func crmDecodeCustomerInput(raw json.RawMessage) (*crmCustomerInput, bool) {
	obj, ok := crmExactKeys(raw, nil, []string{
		"name", "contactName", "contactEmail", "phone", "billingEmail", "domain",
		"taxId", "address", "stripeCustomerId", "notes", "statusId", "ownerAgentId",
		"method", "currency", "tagIds",
	})
	if !ok {
		return nil, false
	}
	nameRaw, hasName := obj["name"]
	currencyRaw, hasCurrency := obj["currency"]
	if !hasName || !hasCurrency || !crmCustomerFieldsValidate(obj) {
		return nil, false
	}
	name, valid := crmDecodeTextField("name", nameRaw)
	if !valid {
		return nil, false
	}
	currency, valid := crmCheckCurrency(currencyRaw)
	if !valid {
		return nil, false
	}
	input := &crmCustomerInput{Name: name, Currency: currency, Text: map[string]string{}}
	for _, field := range crmTextFields {
		if field == "name" {
			continue
		}
		if fieldRaw, present := obj[field]; present {
			value, _ := crmDecodeString(fieldRaw)
			input.Text[field] = value
		}
	}
	if raw, present := obj["statusId"]; present {
		value, _ := crmDecodeIdentifier(raw)
		input.StatusID = &value
	}
	if raw, present := obj["ownerAgentId"]; present {
		value, _ := crmDecodeNullable(raw, crmDecodeIdentifier)
		input.OwnerAgentID = value
	}
	if raw, present := obj["method"]; present {
		value, _ := crmDecodeNullable(raw, crmCheckMethod)
		input.Method = value
	}
	if raw, present := obj["tagIds"]; present {
		ids, valid := crmDecodeIDList(raw, crmLimitCustomerTags)
		if !valid {
			return nil, false
		}
		input.TagIDs = ids
	}
	return input, true
}

func crmDecodeCustomerPatch(raw json.RawMessage) (*crmCustomerPatch, bool) {
	obj, ok := crmExactKeys(raw, nil, []string{
		"name", "contactName", "contactEmail", "phone", "billingEmail", "domain",
		"taxId", "address", "stripeCustomerId", "notes", "statusId", "ownerAgentId",
		"method", "currency",
	})
	if !ok || len(obj) == 0 || !crmCustomerFieldsValidate(obj) {
		return nil, false
	}
	patch := &crmCustomerPatch{Text: map[string]string{}}
	for _, field := range crmTextFields {
		if fieldRaw, present := obj[field]; present {
			value, _ := crmDecodeString(fieldRaw)
			patch.Text[field] = value
		}
	}
	if fieldRaw, present := obj["statusId"]; present {
		value, _ := crmDecodeIdentifier(fieldRaw)
		patch.StatusID = value
		patch.StatusSet = true
	}
	if fieldRaw, present := obj["ownerAgentId"]; present {
		value, _ := crmDecodeNullable(fieldRaw, crmDecodeIdentifier)
		patch.OwnerAgentID = value
		patch.OwnerSet = true
	}
	if fieldRaw, present := obj["method"]; present {
		value, _ := crmDecodeNullable(fieldRaw, crmCheckMethod)
		patch.Method = value
		patch.MethodSet = true
	}
	if fieldRaw, present := obj["currency"]; present {
		value, _ := crmCheckCurrency(fieldRaw)
		patch.Currency = value
		patch.CurrencySet = true
	}
	return patch, true
}

func crmDecodePlanInput(raw json.RawMessage) (*crmPlanInput, bool) {
	obj, ok := crmExactKeys(raw,
		[]string{"customerId", "name", "amountMinor", "every", "startsOn"}, nil)
	if !ok {
		return nil, false
	}
	customerID, ok1 := crmDecodeIdentifier(obj["customerId"])
	name, ok2 := crmDecodeLabel(obj["name"], crmLimitLabel)
	amount, ok3 := crmDecodeAmount(obj["amountMinor"])
	every, ok4 := crmCheckEnum(obj["every"], "month", "quarter", "year", "once")
	startsOn, ok5 := crmCheckDate(obj["startsOn"])
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return nil, false
	}
	return &crmPlanInput{CustomerID: customerID, Name: name, AmountMinor: amount,
		Every: every, StartsOn: startsOn}, true
}

func crmDecodePlanPatch(raw json.RawMessage) (*crmPlanPatch, bool) {
	obj, ok := crmExactKeys(raw, nil, []string{"name", "amountMinor", "every"})
	if !ok || len(obj) == 0 {
		return nil, false
	}
	patch := &crmPlanPatch{}
	if fieldRaw, present := obj["name"]; present {
		value, valid := crmDecodeLabel(fieldRaw, crmLimitLabel)
		if !valid {
			return nil, false
		}
		patch.Name = &value
	}
	if fieldRaw, present := obj["amountMinor"]; present {
		value, valid := crmDecodeAmount(fieldRaw)
		if !valid {
			return nil, false
		}
		patch.AmountMinor = &value
	}
	if fieldRaw, present := obj["every"]; present {
		value, valid := crmCheckEnum(fieldRaw, "month", "quarter", "year", "once")
		if !valid {
			return nil, false
		}
		patch.Every = &value
	}
	return patch, true
}

func crmDecodePaymentInput(raw json.RawMessage) (*crmPaymentInput, bool) {
	obj, ok := crmExactKeys(raw,
		[]string{"customerId", "label", "amountMinor", "dueOn"}, []string{"method", "paidAt"})
	if !ok {
		return nil, false
	}
	customerID, ok1 := crmDecodeIdentifier(obj["customerId"])
	label, ok2 := crmDecodeLabel(obj["label"], crmLimitLabel)
	amount, ok3 := crmDecodeAmount(obj["amountMinor"])
	dueOn, ok4 := crmCheckDate(obj["dueOn"])
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, false
	}
	input := &crmPaymentInput{CustomerID: customerID, Label: label, AmountMinor: amount, DueOn: dueOn}
	if raw, present := obj["method"]; present {
		value, valid := crmDecodeNullable(raw, crmCheckMethod)
		if !valid {
			return nil, false
		}
		input.Method = value
		input.MethodSet = true
	}
	if raw, present := obj["paidAt"]; present {
		value, valid := crmDecodeNullable(raw, crmCheckTimestamp)
		if !valid {
			return nil, false
		}
		input.PaidAt = value
	}
	return input, true
}

func crmDecodePaymentPatch(raw json.RawMessage) (*crmPaymentPatch, bool) {
	obj, ok := crmExactKeys(raw, nil, []string{"label", "amountMinor", "dueOn", "method"})
	if !ok || len(obj) == 0 {
		return nil, false
	}
	patch := &crmPaymentPatch{}
	if fieldRaw, present := obj["label"]; present {
		value, valid := crmDecodeLabel(fieldRaw, crmLimitLabel)
		if !valid {
			return nil, false
		}
		patch.Label = &value
	}
	if fieldRaw, present := obj["amountMinor"]; present {
		value, valid := crmDecodeAmount(fieldRaw)
		if !valid {
			return nil, false
		}
		patch.AmountMinor = &value
	}
	if fieldRaw, present := obj["dueOn"]; present {
		value, valid := crmCheckDate(fieldRaw)
		if !valid {
			return nil, false
		}
		patch.DueOn = &value
	}
	if fieldRaw, present := obj["method"]; present {
		value, valid := crmDecodeNullable(fieldRaw, crmCheckMethod)
		if !valid {
			return nil, false
		}
		patch.Method = value
		patch.MethodSet = true
	}
	return patch, true
}

func crmDecodeSplitParts(raw json.RawMessage) ([]crmSplitPart, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil ||
		len(items) < 2 || len(items) > crmLimitSplitParts {
		return nil, false
	}
	out := make([]crmSplitPart, 0, len(items))
	for _, item := range items {
		obj, ok := crmExactKeys(item, []string{"amountMinor", "dueOn"}, nil)
		if !ok {
			return nil, false
		}
		amount, ok1 := crmDecodeAmount(obj["amountMinor"])
		dueOn, ok2 := crmCheckDate(obj["dueOn"])
		if !ok1 || !ok2 || amount <= 0 {
			return nil, false
		}
		out = append(out, crmSplitPart{AmountMinor: amount, DueOn: dueOn})
	}
	return out, true
}

var crmProposedKinds = []string{
	"customer-create", "customer-update", "customer-tags", "plan-create", "plan-update",
	"plan-end", "payment-create", "payment-update", "payment-paid", "payment-split",
}

// crmDecodeChangeFields decodes one proposed-change body
// (isProposedFields). direct=true is the route's CrmChange
// customer-update shape (baseRevision required); direct=false
// is the stored proposed shape.
func crmDecodeChangeBody(obj map[string]json.RawMessage, kind string, direct bool) (*crmChange, bool) {
	change := &crmChange{Kind: kind}
	hasOnly := func(keys ...string) bool {
		for key := range obj {
			found := key == "kind"
			for _, allowed := range keys {
				if key == allowed {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	switch kind {
	case "customer-create":
		if !hasOnly("customer") {
			return nil, false
		}
		customer, ok := crmDecodeCustomerInput(obj["customer"])
		if !ok {
			return nil, false
		}
		change.Customer = customer
	case "customer-update":
		keys := []string{"customerId", "patch"}
		if direct {
			keys = append(keys, "baseRevision")
		}
		if !hasOnly(keys...) {
			return nil, false
		}
		customerID, hasID := obj["customerId"]
		patchRaw, hasPatch := obj["patch"]
		if !hasID || !hasPatch {
			return nil, false
		}
		id, ok := crmDecodeIdentifier(customerID)
		if !ok {
			return nil, false
		}
		patch, ok := crmDecodeCustomerPatch(patchRaw)
		if !ok {
			return nil, false
		}
		change.CustomerID = id
		change.Patch = patch
		if direct {
			revision, ok := crmDecodeSafeInt(obj["baseRevision"])
			if !ok || revision < 1 {
				return nil, false
			}
			change.BaseRevision = &revision
		}
	case "customer-tags":
		if !hasOnly("customerId", "tagIds") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(obj["customerId"])
		ids, ok2 := crmDecodeIDList(obj["tagIds"], crmLimitCustomerTags)
		if !ok1 || !ok2 {
			return nil, false
		}
		change.CustomerID = id
		change.TagIDs = ids
	case "plan-create":
		if !hasOnly("plan") {
			return nil, false
		}
		plan, ok := crmDecodePlanInput(obj["plan"])
		if !ok {
			return nil, false
		}
		change.Plan = plan
	case "plan-update":
		if !hasOnly("planId", "patch") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(obj["planId"])
		patch, ok2 := crmDecodePlanPatch(obj["patch"])
		if !ok1 || !ok2 {
			return nil, false
		}
		change.PlanID = id
		change.PatchPlan = patch
	case "plan-end":
		if !hasOnly("planId", "endsOn") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(obj["planId"])
		endsOn, ok2 := crmCheckDate(obj["endsOn"])
		if !ok1 || !ok2 {
			return nil, false
		}
		change.PlanID = id
		change.EndsOn = endsOn
	case "payment-create":
		if !hasOnly("payment") {
			return nil, false
		}
		payment, ok := crmDecodePaymentInput(obj["payment"])
		if !ok {
			return nil, false
		}
		change.Payment = payment
	case "payment-update":
		if !hasOnly("paymentId", "patch") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(obj["paymentId"])
		patch, ok2 := crmDecodePaymentPatch(obj["patch"])
		if !ok1 || !ok2 {
			return nil, false
		}
		change.PaymentID = id
		change.PatchPayment = patch
	case "payment-paid":
		if !hasOnly("paymentIds", "paidAt") {
			return nil, false
		}
		ids, ok1 := crmDecodeIDList(obj["paymentIds"], crmLimitPaymentIDs)
		paidAt, ok2 := crmDecodeNullable(obj["paidAt"], crmCheckTimestamp)
		if !ok1 || !ok2 || len(ids) == 0 {
			return nil, false
		}
		change.PaymentIDs = ids
		change.PaidAt = paidAt
	case "payment-split":
		if !hasOnly("paymentId", "parts") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(obj["paymentId"])
		parts, ok2 := crmDecodeSplitParts(obj["parts"])
		if !ok1 || !ok2 {
			return nil, false
		}
		change.PaymentID = id
		change.Parts = parts
	default:
		return nil, false
	}
	return change, true
}

// decodeCrmProposedChange is isCrmProposedChange (stored
// proposals; also the validity gate for overview rows).
func decodeCrmProposedChange(raw json.RawMessage) (*crmChange, error) {
	obj, ok := crmExactKeys(raw, []string{"kind"}, nil)
	if !ok {
		// Probe again with all keys allowed to classify by kind.
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
			return nil, errInvalid("Invalid CRM change.")
		}
		obj = probe
	}
	kind, ok := crmCheckEnum(obj["kind"], crmProposedKinds...)
	if !ok {
		return nil, errInvalid("Invalid CRM change.")
	}
	change, valid := crmDecodeChangeBody(obj, kind, false)
	if !valid {
		return nil, errInvalid("Invalid CRM change.")
	}
	return change, nil
}

// decodeCrmChange is isCrmChange (the route's apply body).
func decodeCrmChange(raw json.RawMessage) (*crmChange, bool) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil || probe == nil {
		return nil, false
	}
	kind, ok := crmDecodeString(probe["kind"])
	if !ok {
		return nil, false
	}
	if crmOneOf(kind, crmProposedKinds...) {
		return crmDecodeChangeBody(probe, kind, true)
	}
	change := &crmChange{Kind: kind}
	hasOnly := func(keys ...string) bool {
		for key := range probe {
			found := key == "kind"
			for _, allowed := range keys {
				if key == allowed {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	switch kind {
	case "customer-delete":
		if !hasOnly("customerId") {
			return nil, false
		}
		id, ok := crmDecodeIdentifier(probe["customerId"])
		if !ok {
			return nil, false
		}
		change.CustomerID = id
	case "tag-create":
		if !hasOnly("label") {
			return nil, false
		}
		label, ok := crmDecodeLabel(probe["label"], crmLimitTag)
		if !ok {
			return nil, false
		}
		change.Label = label
	case "tag-delete":
		if !hasOnly("tagId") {
			return nil, false
		}
		id, ok := crmDecodeIdentifier(probe["tagId"])
		if !ok {
			return nil, false
		}
		change.TagID = id
	case "status-create":
		if !hasOnly("label") {
			return nil, false
		}
		label, ok := crmDecodeLabel(probe["label"], crmLimitLabel)
		if !ok {
			return nil, false
		}
		change.Label = label
	case "status-rename":
		if !hasOnly("statusId", "label") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["statusId"])
		label, ok2 := crmDecodeLabel(probe["label"], crmLimitLabel)
		if !ok1 || !ok2 {
			return nil, false
		}
		change.StatusID = id
		change.Label = label
	case "status-delete":
		if !hasOnly("statusId", "replaceWith") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["statusId"])
		replaceWith, ok2 := crmDecodeIdentifier(probe["replaceWith"])
		if !ok1 || !ok2 || id == replaceWith {
			return nil, false
		}
		change.StatusID = id
		change.ReplaceWith = replaceWith
	case "plan-delete":
		if !hasOnly("planId") {
			return nil, false
		}
		id, ok := crmDecodeIdentifier(probe["planId"])
		if !ok {
			return nil, false
		}
		change.PlanID = id
	case "payment-delete":
		if !hasOnly("paymentId") {
			return nil, false
		}
		id, ok := crmDecodeIdentifier(probe["paymentId"])
		if !ok {
			return nil, false
		}
		change.PaymentID = id
	case "private-fields":
		if !hasOnly("fields") {
			return nil, false
		}
		var items []json.RawMessage
		if err := json.Unmarshal(probe["fields"], &items); err != nil || items == nil {
			return nil, false
		}
		fields := make([]string, 0, len(items))
		seen := map[string]bool{}
		for _, item := range items {
			field, valid := crmCheckEnum(item, crmPrivateFields...)
			if !valid || seen[field] {
				return nil, false
			}
			seen[field] = true
			fields = append(fields, field)
		}
		change.Fields = fields
	case "agent-access":
		if !hasOnly("agentIds") {
			return nil, false
		}
		ids, ok := crmDecodeIDList(probe["agentIds"], crmLimitAgents)
		if !ok {
			return nil, false
		}
		change.AgentIDs = ids
	case "proposal-decide":
		if !hasOnly("proposalId", "approve") {
			return nil, false
		}
		id, ok1 := crmDecodeIdentifier(probe["proposalId"])
		approve, ok2 := crmDecodeBool(probe["approve"])
		if !ok1 || !ok2 {
			return nil, false
		}
		change.ProposalID = id
		change.Approve = approve
	default:
		return nil, false
	}
	return change, true
}

// crmActorOf builds the person actor the Bun route derives
// from the member (id, and the name||email||username chain
// sliced to 200 UTF-16 units). This host's peer carries only
// the member id, so the name is the id (see crm_email.go).
func crmActorOf(req Request) CrmActor {
	id := req.Peer.MemberID
	if id == "" {
		id = req.Member
	}
	actor := CrmActor{Kind: "person"}
	if id == "" {
		return actor
	}
	idCopy := id
	actor.ID = &idCopy
	name := sliceUTF16(id, 200)
	actor.Name = &name
	return actor
}

// sliceUTF16 caps s at maximum UTF-16 units without splitting
// a surrogate pair (JS .slice(0, n) can split one; the actor
// name is display-only here).
func sliceUTF16(s string, maximum int) string {
	units := 0
	for i, r := range s {
		width := 1
		if r > 0xFFFF {
			width = 2
		}
		if units+width > maximum {
			return s[:i]
		}
		units += width
	}
	return s
}

func crmOverview(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		overview, err := deps.Crm.Overview(ctx)
		if err != nil {
			return Result{}, crmHTTPError(err)
		}
		return Result{Status: http.StatusOK, Body: overview}, nil
	}
}

type crmCustomersPage struct {
	Customers []CrmCustomer `json:"customers"`
	Next      *int64        `json:"next"`
}

func crmCustomers(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, nil, []string{"after"})
		if !ok {
			return Result{}, errInvalid("Invalid CRM customers request.")
		}
		var after *int64
		if raw, present := obj["after"]; present {
			n, valid := crmDecodeSafeInt(raw)
			if !valid || n < 1 {
				return Result{}, errInvalid("Invalid CRM customers request.")
			}
			after = &n
		}
		customers, next, err := deps.Crm.Customers(ctx, after)
		if err != nil {
			return Result{}, crmHTTPError(err)
		}
		return Result{Status: http.StatusOK, Body: crmCustomersPage{Customers: customers, Next: next}}, nil
	}
}

type crmPaymentsPage struct {
	Payments []CrmPayment `json:"payments"`
	Next     *string      `json:"next"`
}

func crmPayments(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"state"}, []string{"customerId", "after"})
		if !ok {
			return Result{}, errInvalid("Invalid CRM payments request.")
		}
		state, valid := crmCheckEnum(obj["state"], "open", "paid")
		if !valid {
			return Result{}, errInvalid("Invalid CRM payments request.")
		}
		var customerID, after *string
		if raw, present := obj["customerId"]; present {
			value, valid := crmDecodeIdentifier(raw)
			if !valid {
				return Result{}, errInvalid("Invalid CRM payments request.")
			}
			customerID = &value
		}
		if raw, present := obj["after"]; present {
			value, valid := crmDecodeBounded(raw, 128)
			if !valid || value == "" {
				return Result{}, errInvalid("Invalid CRM payments request.")
			}
			after = &value
		}
		payments, next, err := deps.Crm.Payments(ctx, state, customerID, after)
		if err != nil {
			return Result{}, crmHTTPError(err)
		}
		return Result{Status: http.StatusOK, Body: crmPaymentsPage{Payments: payments, Next: next}}, nil
	}
}

type crmActivityPage struct {
	Activity []CrmActivity `json:"activity"`
	Next     *string       `json:"next"`
}

func crmActivity(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"customerId"}, []string{"after"})
		if !ok {
			return Result{}, errInvalid("Invalid CRM activity request.")
		}
		customerID, valid := crmDecodeIdentifier(obj["customerId"])
		if !valid {
			return Result{}, errInvalid("Invalid CRM activity request.")
		}
		var after *string
		if raw, present := obj["after"]; present {
			value, valid := crmDecodeBounded(raw, 128)
			if !valid || value == "" {
				return Result{}, errInvalid("Invalid CRM activity request.")
			}
			after = &value
		}
		activity, next, err := deps.Crm.Activity(ctx, customerID, after)
		if err != nil {
			return Result{}, crmHTTPError(err)
		}
		return Result{Status: http.StatusOK, Body: crmActivityPage{Activity: activity, Next: next}}, nil
	}
}

func crmApply(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		change, ok := decodeCrmChange(req.Body)
		if !ok {
			return Result{}, errInvalid("Invalid CRM change.")
		}
		result, err := deps.Crm.Apply(ctx, change, crmActorOf(req))
		if err != nil {
			return Result{}, crmHTTPError(err)
		}
		if result.OK && deps.OnCrmChanged != nil {
			deps.OnCrmChanged()
		}
		return Result{Status: http.StatusOK, Body: result}, nil
	}
}

type crmSettingsBody struct {
	Enabled bool `json:"enabled"`
}

func crmSettings(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: crmSettingsBody{Enabled: deps.Crm.Settings()}}, nil
	}
}

func crmSetSettings(deps CrmEmailDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		obj, ok := crmExactKeys(req.Body, []string{"enabled"}, nil)
		if !ok {
			return Result{}, errInvalid("Invalid CRM settings.")
		}
		enabled, valid := crmDecodeBool(obj["enabled"])
		if !valid {
			return Result{}, errInvalid("Invalid CRM settings.")
		}
		changed, err := deps.Crm.SetSettings(enabled)
		if err != nil {
			return Result{}, err
		}
		if changed && deps.OnCrmChanged != nil {
			deps.OnCrmChanged()
		}
		return Result{Status: http.StatusOK, Body: crmSettingsBody{Enabled: enabled}}, nil
	}
}
