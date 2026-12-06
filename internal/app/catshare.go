package app

import (
	"sort"

	"controle-gastos/internal/finance"
)

// CategoryAvgMonths is how many closed months make a category's monthly average.
const CategoryAvgMonths = ForecastWindow

// minAvgMonths is how many of those months need data for an average: one month is not a usual value.
const minAvgMonths = 2

// MonthCategory is one category's slice of a month: what it summed, its share
// of the month's total and its monthly average over the closed months before.
type MonthCategory struct {
	Name   string
	Bucket finance.Bucket // group holding most of the category's money (bar color)
	Count  int
	Total  int64
	Pct    float64 // share of the month's total, 0..1
	Avg    int64   // monthly average over CategoryMonth.AvgMonths (0 = none)
}

// Above reports whether the month is over the category's average.
func (c MonthCategory) Above() bool { return c.Avg > 0 && c.Total > c.Avg }

// CategoryMonth is a month's spending (or income) split by category, each
// with its monthly average over the closed months before.
type CategoryMonth struct {
	Month finance.Month
	Total int64
	Cats  []MonthCategory // largest first
	// The average samples [AvgFrom, AvgTo]: the CategoryAvgMonths closed
	// months before the month (or before the current one, for a future
	// month), dividing by AvgMonths, the ones with any entry of the kind
	// (months before the wallet had data don't count as zero). Zero
	// AvgMonths = not enough history.
	AvgFrom, AvgTo finance.Month
	AvgMonths      int
}

// Max is the longest bar: a category's total or its average.
func (c CategoryMonth) Max() int64 {
	var m int64
	for _, s := range c.Cats {
		m = max(m, s.Total, s.Avg)
	}
	return m
}

// MonthCategories splits the month's entries of kind by category, as the
// Receitas/Gastos page counts them (a card purchase in the month its fatura
// is due), with each category's share and its monthly average.
func (s *Service) MonthCategories(kind finance.Kind, sel finance.Month) (CategoryMonth, error) {
	if _, err := ParseKind(string(kind)); err != nil {
		return CategoryMonth{}, err
	}
	cur := finance.MonthOf(s.Today())
	if sel == 0 {
		sel = cur
	}
	es, _, err := s.st.Entries(min(sel, cur).Add(-CategoryAvgMonths-cardLag), sel)
	if err != nil {
		return CategoryMonth{}, err
	}
	return categoryMonth(es, kind, sel, cur), nil
}

// categoryMonth builds the month's split from entries covering the average's window.
func categoryMonth(es []finance.Entry, kind finance.Kind, sel, cur finance.Month) CategoryMonth {
	base := min(sel, cur) // only closed months make the average
	out := CategoryMonth{Month: sel, AvgFrom: base.Add(-CategoryAvgMonths), AvgTo: base.Add(-1)}
	idx := map[string]int{}
	groups := map[string]map[finance.Bucket]int64{}
	sums := map[string]int64{}
	months := map[finance.Month]bool{}
	for _, e := range es {
		if e.Kind != kind || e.Transfer() {
			continue
		}
		m := e.Month()
		if m == sel {
			i, ok := idx[e.Category]
			if !ok {
				i = len(out.Cats)
				idx[e.Category] = i
				out.Cats = append(out.Cats, MonthCategory{Name: e.Category})
				groups[e.Category] = map[finance.Bucket]int64{}
			}
			out.Cats[i].Total += e.Amount
			out.Cats[i].Count++
			groups[e.Category][e.Group()] += e.Amount
			out.Total += e.Amount
		}
		// unconfirmed occurrences of past months did not happen (yet): not history
		if m >= out.AvgFrom && m <= out.AvgTo && !e.Projected {
			months[m] = true
			sums[e.Category] += e.Amount
		}
	}
	if len(months) >= minAvgMonths {
		out.AvgMonths = len(months)
	}
	for i := range out.Cats {
		c := &out.Cats[i]
		for _, b := range []finance.Bucket{finance.Card, finance.Fixed, finance.Other} {
			if c.Bucket == "" || groups[c.Name][b] > groups[c.Name][c.Bucket] {
				c.Bucket = b
			}
		}
		if out.Total > 0 {
			c.Pct = float64(c.Total) / float64(out.Total)
		}
		if n := int64(out.AvgMonths); n > 0 {
			c.Avg = (sums[c.Name] + n/2) / n
		}
	}
	sort.SliceStable(out.Cats, func(i, j int) bool {
		if out.Cats[i].Total != out.Cats[j].Total {
			return out.Cats[i].Total > out.Cats[j].Total
		}
		return out.Cats[i].Name < out.Cats[j].Name
	})
	return out
}
