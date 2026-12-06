package app

import (
	"fmt"
	"strings"

	"controle-gastos/internal/db"
	"controle-gastos/internal/finance"
)

// systemCategories are found by name by the app itself (the undetailed part
// of a fatura, the installments of a financing): renaming them would break
// that, so they keep their names and can only be deleted while unused.
var systemCategories = []string{finance.RestCategory, LoanCategory}

func isSystemCategory(c db.Category) bool {
	if fold(c.Name) == fold(finance.TransferCategory) { // both kinds: money in and out
		return true
	}
	if c.Kind != finance.Expense {
		return false
	}
	for _, n := range systemCategories {
		if fold(n) == fold(c.Name) {
			return true
		}
	}
	return false
}

// createCategory creates (name, kind). An expense category named Reforma
// starts out of the day-to-day spending, as it always was.
func (s *Service) createCategory(name string, kind finance.Kind) (int64, error) {
	id, err := s.st.EnsureCategory(name, kind)
	if err == nil && kind == finance.Expense && fold(name) == fold(finance.ReformCategory) {
		err = s.st.SetCategoryInBudget(id, false)
	}
	return id, err
}

// CategoryInfo is a category with what points at it.
type CategoryInfo struct {
	db.Category
	db.CategoryUse
	System bool // used by the app by name: can't be renamed
}

// CategoryList lists the categories (kind "" = all) with their use.
func (s *Service) CategoryList(kind finance.Kind) ([]CategoryInfo, error) {
	cats, err := s.st.Categories(kind)
	if err != nil {
		return nil, err
	}
	uses, err := s.st.CategoryUses()
	if err != nil {
		return nil, err
	}
	out := make([]CategoryInfo, len(cats))
	for i, c := range cats {
		out[i] = CategoryInfo{Category: c, CategoryUse: uses[c.ID], System: isSystemCategory(c)}
	}
	return out, nil
}

func (s *Service) category(id int64) (db.Category, error) {
	c, err := s.st.Category(id)
	if err != nil {
		return c, notFound(err, "categoria")
	}
	return c, nil
}

// RenameCategory renames a category; every transaction, recurrence and
// remembered merchant follows it. A name another category of the same kind
// already has is refused: merge them with DeleteCategory instead.
func (s *Service) RenameCategory(id int64, name string) (db.Category, error) {
	c, err := s.category(id)
	if err != nil {
		return c, err
	}
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return c, invalid("informe o novo nome da categoria")
	}
	if len([]rune(name)) > 60 {
		return c, invalid("nome muito longo (máximo 60 caracteres)")
	}
	if name == c.Name {
		return c, nil
	}
	if isSystemCategory(c) && fold(name) != fold(c.Name) {
		return c, invalid("a categoria %q é usada pelo app pelo nome e não pode ser renomeada", c.Name)
	}
	if o, ok, err := s.findCategory(c.Kind, name); err != nil {
		return c, err
	} else if ok && o.ID != c.ID {
		return c, invalid("já existe a categoria %q; para juntar as duas, exclua %q movendo os lançamentos para %q", o.Name, c.Name, o.Name)
	}
	if err := s.st.RenameCategory(id, name); err != nil {
		return c, err
	}
	c.Name = name
	return c, nil
}

// DeleteCategoryResult says what deleting a category did.
type DeleteCategoryResult struct {
	Deleted db.Category
	Into    db.Category    // where its use went (zero when it had none)
	Moved   db.CategoryUse // what was moved
}

// DeleteCategory deletes a category. One in use (transactions, recurrences
// or remembered merchants) is only deleted with a destination of the same
// kind: everything is moved there first, which merges the two.
func (s *Service) DeleteCategory(id int64, into CategoryRef) (DeleteCategoryResult, error) {
	var res DeleteCategoryResult
	c, err := s.category(id)
	if err != nil {
		return res, err
	}
	res.Deleted = c
	uses, err := s.st.CategoryUses()
	if err != nil {
		return res, err
	}
	use := uses[id]
	hasDest := into.ID != 0 || strings.TrimSpace(into.Name) != ""
	if !use.InUse() && !hasDest {
		return res, s.st.DeleteCategory(id)
	}
	if !hasDest {
		return res, invalid("a categoria %q tem %s: escolha para qual categoria movê-los antes de excluir", c.Name, useText(use))
	}
	if use.InUse() && isSystemCategory(c) {
		return res, invalid("a categoria %q é usada pelo app pelo nome e tem %s; ela só pode ser excluída sem uso", c.Name, useText(use))
	}
	dest, err := s.resolveCategory(c.Kind, into)
	if err != nil {
		return res, err
	}
	if dest.ID == c.ID {
		return res, invalid("escolha outra categoria como destino")
	}
	err = s.st.InTx(func(st *db.Store) error {
		if err := st.MoveCategory(c.ID, dest.ID); err != nil {
			return err
		}
		return st.DeleteCategory(c.ID)
	})
	if err != nil {
		return res, err
	}
	res.Into, res.Moved = dest, use
	return res, nil
}

// useText describes a category's use in Portuguese ("3 lançamentos e 1 recorrência").
func useText(u db.CategoryUse) string {
	var parts []string
	add := func(n int, one, many string) {
		if n == 1 {
			parts = append(parts, "1 "+one)
		} else if n > 1 {
			parts = append(parts, fmt.Sprintf("%d %s", n, many))
		}
	}
	add(u.Transactions, "lançamento", "lançamentos")
	add(u.Recurrences, "recorrência", "recorrências")
	add(u.Rules, "memória de estabelecimento", "memórias de estabelecimento")
	switch len(parts) {
	case 0:
		return "nenhum uso"
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " e " + parts[len(parts)-1]
}

// UseText describes a category's use in Portuguese, for the UI.
func UseText(u db.CategoryUse) string { return useText(u) }

// SetCategoryInBudget sets whether an expense category counts as day-to-day
// spending: in the budget and in the spending forecast.
func (s *Service) SetCategoryInBudget(id int64, in bool) (db.Category, error) {
	c, err := s.category(id)
	if err != nil {
		return c, err
	}
	if c.Kind != finance.Expense {
		return c, invalid("só categorias de gasto entram no orçamento")
	}
	if err := s.st.SetCategoryInBudget(id, in); err != nil {
		return c, err
	}
	c.InBudget = in
	return c, nil
}

// SetBudgetCategories sets, at once, which expense categories count as
// day-to-day spending: the ones in ids count, every other one stays out.
func (s *Service) SetBudgetCategories(ids []int64) error {
	cats, err := s.st.Categories(finance.Expense)
	if err != nil {
		return err
	}
	in := map[int64]bool{}
	for _, id := range ids {
		in[id] = true
	}
	known := map[int64]bool{}
	for _, c := range cats {
		known[c.ID] = true
	}
	for id := range in {
		if !known[id] {
			return invalid("categoria inválida")
		}
	}
	return s.st.InTx(func(st *db.Store) error {
		for _, c := range cats {
			if c.InBudget != in[c.ID] {
				if err := st.SetCategoryInBudget(c.ID, in[c.ID]); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// BudgetBreakdown shows how month m's budget (0 = this month) is computed:
// purchases by category, counted or not, and what always stays out.
func (s *Service) BudgetBreakdown(m finance.Month) (finance.BudgetBreakdown, error) {
	today := s.Today()
	if m == 0 {
		m = finance.MonthOf(today)
	}
	es, _, err := s.st.Entries(m, m) // the same entries Budget counts
	if err != nil {
		return finance.BudgetBreakdown{}, err
	}
	if m < finance.MonthOf(today) {
		today = m.Last()
	}
	return finance.ComputeBudgetBreakdown(es, m, today), nil
}
