/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package usage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

// Price is one model's price per million tokens, in US dollars, with where the figure came from.
type Price struct {
	InputUSDPerMillion  float64 `json:"inputUSDPerMillion"`
	OutputUSDPerMillion float64 `json:"outputUSDPerMillion"`
	// Source names the evidence the two figures were read from.
	// It is required, because a price nobody can trace back is an invented one.
	Source string `json:"source"`
}

// Prices maps a served model name to its price.
// A model absent from the table is unpriced: its tokens are still recorded, and its cost is reported as unknown
// rather than as zero.
type Prices map[string]Price

// pricesFile is the configuration file's shape.
// The prices are pointers so a missing or null one is told apart from an explicit zero.
type pricesFile struct {
	Models map[string]struct {
		InputUSDPerMillion  *float64 `json:"inputUSDPerMillion"`
		OutputUSDPerMillion *float64 `json:"outputUSDPerMillion"`
		Source              string   `json:"source"`
	} `json:"models"`
}

// LoadPrices reads a price table and refuses one that cannot be traced or cannot be a price.
func LoadPrices(path string) (Prices, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read price table %s: %w", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	// A misspelt key would otherwise leave a price at zero, and a zero price bills nothing without saying so.
	dec.DisallowUnknownFields()
	var f pricesFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("parse price table %s: %w", path, err)
	}
	// A second document after the first would otherwise be ignored, so a table edited by appending would load the old
	// prices without a word.
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse price table %s: content after the table", path)
	}
	if len(f.Models) == 0 {
		return nil, fmt.Errorf("price table %s prices no model", path)
	}
	out := make(Prices, len(f.Models))
	for model, p := range f.Models {
		if strings.TrimSpace(model) == "" {
			return nil, fmt.Errorf("price table %s has an entry with no model name", path)
		}
		if strings.TrimSpace(p.Source) == "" {
			return nil, fmt.Errorf("price table %s: %s has no source", path, model)
		}
		// A missing price would decode as zero and report the model as priced and free, where it is unpriced.
		if p.InputUSDPerMillion == nil || p.OutputUSDPerMillion == nil {
			return nil, fmt.Errorf("price table %s: %s must state both an input and an output price, 0 included", path, model)
		}
		for _, v := range []float64{*p.InputUSDPerMillion, *p.OutputUSDPerMillion} {
			if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("price table %s: %s has price %v, which is not a price", path, model, v)
			}
		}
		out[model] = Price{InputUSDPerMillion: *p.InputUSDPerMillion, OutputUSDPerMillion: *p.OutputUSDPerMillion, Source: p.Source}
	}
	return out, nil
}

// Cost is the dollars the given tokens cost and the source of the price used, and false when the model is unpriced.
func (p Prices) Cost(model string, input, output int64) (float64, string, bool) {
	price, ok := p[model]
	if !ok {
		return 0, "", false
	}
	return float64(input)*price.InputUSDPerMillion/1e6 + float64(output)*price.OutputUSDPerMillion/1e6, price.Source, true
}
