package sync

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/fishdivinity/beehive/internal/contract"
)

// userGlobalEntities 是同步通道分流的唯一依据；客户端传来的 change.scope 不参与判定。
var userGlobalEntities = map[string]bool{
	"account":                true,
	"category":               true,
	"tag":                    true,
	"exchange_rate_override": true,
}

// passThroughLedgerEntities 是 ledger-scoped 但不走投影表的元数据实体。
var passThroughLedgerEntities = map[string]bool{
	"ledger":          true,
	"ledger_snapshot": true,
}

type (
	upsertHandler func(ctx context.Context, tx *sql.Tx, e *Engine, ref *ledgerRef, userID string, sourceSeq int64, syncID string, payload map[string]any, now time.Time) error
	deleteHandler func(ctx context.Context, tx *sql.Tx, e *Engine, ref *ledgerRef, userID, syncID string) error
)

var ledgerUpsertDispatch = map[string]upsertHandler{
	"transaction": upsertLedgerEntity("transaction"),
	"budget":      upsertLedgerEntity("budget"),
}

var ledgerDeleteDispatch = map[string]deleteHandler{
	"transaction": deleteLedgerEntity("transaction"),
	"budget":      deleteLedgerEntity("budget"),
}

var userUpsertDispatch = map[string]upsertHandler{
	"account":                upsertUserEntity("account"),
	"category":               upsertUserEntity("category"),
	"tag":                    upsertUserEntity("tag"),
	"exchange_rate_override": upsertUserEntity("exchange_rate_override"),
}

var userDeleteDispatch = map[string]deleteHandler{
	"account":                deleteUserEntity("account"),
	"category":               deleteUserEntity("category"),
	"tag":                    deleteUserEntity("tag"),
	"exchange_rate_override": deleteUserEntity("exchange_rate_override"),
}

// ValidateDispatch 在启动时核对四张分派表的键集合与生成物 contract.MergeSpecs 一致。
// 新增实体若只补了其中一处，这里会直接失败而不是等某条 push 才静默空转。
func ValidateDispatch() error {
	return validateDispatchKeys(
		contract.MergeSpecs,
		keysOfUpsert(ledgerUpsertDispatch),
		keysOfDelete(ledgerDeleteDispatch),
		keysOfUpsert(userUpsertDispatch),
		keysOfDelete(userDeleteDispatch),
	)
}

func keysOfUpsert(m map[string]upsertHandler) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func keysOfDelete(m map[string]deleteHandler) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

func validateDispatchKeys(specs []contract.MergeSpec, ledgerUpsert, ledgerDelete, userUpsert, userDelete map[string]bool) error {
	wantLedger := map[string]bool{}
	wantUser := map[string]bool{}
	for _, spec := range specs {
		switch spec.Scope {
		case ScopeLedger:
			wantLedger[spec.Entity] = true
		case ScopeUser:
			wantUser[spec.Entity] = true
		default:
			return fmt.Errorf("contract.MergeSpecs 出现未知作用域 %q（实体 %s）", spec.Scope, spec.Entity)
		}
	}
	checks := []struct {
		name string
		want map[string]bool
		got  map[string]bool
	}{
		{"ledgerUpsertDispatch", wantLedger, ledgerUpsert},
		{"ledgerDeleteDispatch", wantLedger, ledgerDelete},
		{"userUpsertDispatch", wantUser, userUpsert},
		{"userDeleteDispatch", wantUser, userDelete},
	}
	for _, c := range checks {
		for k := range c.want {
			if !c.got[k] {
				return fmt.Errorf("%s 缺少实体 %q（contract.MergeSpecs 已声明）", c.name, k)
			}
		}
		for k := range c.got {
			if !c.want[k] {
				return fmt.Errorf("%s 多出实体 %q（contract.MergeSpecs 未声明）", c.name, k)
			}
		}
	}
	return nil
}

func isKnownEntity(entityType string) bool {
	if userGlobalEntities[entityType] || passThroughLedgerEntities[entityType] {
		return true
	}
	_, ok := ledgerUpsertDispatch[entityType]
	return ok
}

func knownEntityList() []string {
	seen := map[string]bool{}
	for k := range userGlobalEntities {
		seen[k] = true
	}
	for k := range passThroughLedgerEntities {
		seen[k] = true
	}
	for k := range ledgerUpsertDispatch {
		seen[k] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
