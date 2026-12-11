// Package catalogfeed admits retriever output onto the catalog builder's
// input lane.
//
// A retriever module hosted in this node ingests through storage_ingest and
// the node's dataset publication (the SDN publish path: source tags, then
// auto_publish's $PNM). The catalog builder flows already read one provider,
// catalog-inputs, and select a product with serve-rule.json. Records whose
// schema those flows consume (OMM, OCM, CAT, SPW) are copied onto that
// provider under the retriever's source name, so the builder does not need a
// second daemon or a file drop to see them.
//
// NCD, DPM and the other retriever envelopes stay on the retriever's own
// publication. Turning a raw ephemeris file into an $OCM is still the
// ephemeris-ocm derivation; this package does not invent that product.
package catalogfeed

import "strings"

// Provider is the provider id load-inputs and the catalog builder flows use.
const Provider = "catalog-inputs"

// builderSchemas are the standards the catalog builder's input lane stores.
var builderSchemas = map[string]struct{}{
	"OMM.fbs": {},
	"OCM.fbs": {},
	"CAT.fbs": {},
	"SPW.fbs": {},
}

// Admission is one copy onto the builder's input lane.
type Admission struct {
	ProviderID string
	SourceName string
}

// Admit reports whether an ingest from a hosted retriever instance should
// also be stored for the catalog builder.
//
// producerID is the module runtime id (plugin id, or pluginID@instance).
// An ingest that is already on the builder's provider is not copied again.
func Admit(producerID, schema, providerID, sourceName string) (Admission, bool) {
	if strings.TrimSpace(providerID) == Provider {
		return Admission{}, false
	}
	canonical := canonicalSchema(schema)
	if _, ok := builderSchemas[canonical]; !ok {
		return Admission{}, false
	}
	instance, ok := InstanceName(producerID)
	if !ok {
		return Admission{}, false
	}
	source := strings.TrimSpace(sourceName)
	if source == "" {
		source = instance
	}
	return Admission{ProviderID: Provider, SourceName: source}, true
}

// InstanceName returns the instance key of a runtime id plugin@instance.
func InstanceName(runtimeID string) (string, bool) {
	runtimeID = strings.TrimSpace(runtimeID)
	at := strings.LastIndex(runtimeID, "@")
	if at <= 0 || at == len(runtimeID)-1 {
		return "", false
	}
	name := runtimeID[at+1:]
	if strings.Contains(name, "@") || name == "" {
		return "", false
	}
	return name, true
}

func canonicalSchema(schema string) string {
	schema = strings.TrimSpace(schema)
	if schema == "" || strings.Contains(schema, ".") {
		return schema
	}
	return schema + ".fbs"
}
