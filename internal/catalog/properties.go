// Custom property values are the dividing line an organization already administers.

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// PropertyValue is one custom property value GitHub holds for a repository.
type PropertyValue struct {
	Name  string
	Value string
}

// maxRepositoryProperties is the nested page asked for per repository.
const maxRepositoryProperties = 100

// propertyNode is a nested connection's shape; `value` is a string for a single-select property
// and a list for a multi-select one.
type propertyNode struct {
	PropertyName string          `json:"propertyName"`
	Value        json.RawMessage `json:"value"`
}

// values flattens one property into one row per value, so "matches if any value matches" is a plain comparison.
func (p propertyNode) values() []PropertyValue {
	if p.PropertyName == "" {
		return nil
	}
	var many []string
	if err := json.Unmarshal(p.Value, &many); err == nil {
		out := make([]PropertyValue, 0, len(many))
		for _, v := range many {
			out = append(out, PropertyValue{Name: p.PropertyName, Value: v})
		}
		return out
	}
	var one string
	if err := json.Unmarshal(p.Value, &one); err != nil {
		return nil
	}
	return []PropertyValue{{Name: p.PropertyName, Value: one}}
}

// restPropertyEntry is one repository in the organization-wide properties walk.
type restPropertyEntry struct {
	RepositoryFullName string `json:"repository_full_name"`
	Properties         []struct {
		PropertyName string          `json:"property_name"`
		Value        json.RawMessage `json:"value"`
	} `json:"properties"`
}

// PropertyDefinition is one property as the organization declares it, not as a repository carries it.
type PropertyDefinition struct {
	Name string
	// HasDefault separates "no default declared" from "the default is the empty string": only the
	// schema can say which value nobody chose.
	HasDefault   bool
	DefaultValue string
	// DefaultValues is a multi-select's default: a repository that chose nothing carries every one,
	// so it has no single default.
	DefaultValues []string
	// ValueType is GitHub's `value_type`; only `multi_select` lets a repository carry two values.
	ValueType string
	// ValuesEditableBy is GitHub's `values_editable_by`; empty is unknown, never "anybody".
	ValuesEditableBy string
}

// PropertySchema reads what an account declares its custom properties to be: one call for the
// organization, for both routes, since GraphQL exposes the values on a repository but not the schema.
func (c *Client) PropertySchema(ctx context.Context, account string) ([]PropertyDefinition, error) {
	if account == "" || strings.ContainsAny(account, "/?#") {
		return nil, fmt.Errorf("account %q is not a valid name", account)
	}
	var page []struct {
		PropertyName     string          `json:"property_name"`
		DefaultValue     json.RawMessage `json:"default_value"`
		ValueType        string          `json:"value_type"`
		ValuesEditableBy string          `json:"values_editable_by"`
	}
	endpoint := fmt.Sprintf("%s/orgs/%s/properties/schema", c.baseURL, url.PathEscape(account))
	if _, err := c.getJSON(ctx, endpoint, &page, "the property schema for "+account); err != nil {
		return nil, err
	}

	out := make([]PropertyDefinition, 0, len(page))
	for _, p := range page {
		d := PropertyDefinition{Name: p.PropertyName, ValueType: p.ValueType,
			ValuesEditableBy: p.ValuesEditableBy}
		one, many := defaultOf(p.DefaultValue)
		if one != nil {
			d.HasDefault, d.DefaultValue = true, *one
		}
		d.DefaultValues = many
		out = append(out, d)
	}
	return out, nil
}

// defaultOf reads GitHub's `default_value`: one value, a multi-select's list, or none at all.
// Anything else is no default rather than a failed schema, which would leave every default unknown.
func defaultOf(raw json.RawMessage) (one *string, many []string) {
	if err := json.Unmarshal(raw, &many); err == nil && many != nil {
		return nil, many
	}
	if err := json.Unmarshal(raw, &one); err == nil {
		return one, nil
	}
	return nil, nil
}

// attachRESTProperties reads every repository's values in one walk and joins them to the listing.
//
// Joining on name is the weakness: a repository renamed between the two walks is attributed to
// neither, which is why GraphQL, where the values arrive joined, is the preferred route.
//
// Any failure leaves the values *unknown* rather than empty, and says why: losing the listing over a
// permission that only affects grouping would be the wrong trade, and reporting the grouping as
// empty would be a claim nobody established.
func (c *Client) attachRESTProperties(
	ctx context.Context, account string, repos []Repository,
) (read bool, why string) {
	if len(repos) == 0 {
		return false, "no repositories to read properties for"
	}
	next := fmt.Sprintf("%s/orgs/%s/properties/values?per_page=%d",
		c.baseURL, url.PathEscape(account), reposPerPage)

	byName := map[string][]PropertyValue{}
	err := eachPage(ctx, c, next, "property values for "+account, func(page []restPropertyEntry) bool {
		for _, entry := range page {
			key := strings.ToLower(entry.RepositoryFullName)
			for _, p := range entry.Properties {
				node := propertyNode{PropertyName: p.PropertyName, Value: p.Value}
				byName[key] = append(byName[key], node.values()...)
			}
		}
		return false
	})
	if err != nil {
		return false, err.Error()
	}

	for i := range repos {
		repos[i].Properties = byName[strings.ToLower(repos[i].FullName)]
	}
	return true, ""
}
