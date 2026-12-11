package catalogfeed

import "testing"

func TestAdmitCopiesBuilderSchemasFromInstances(t *testing.T) {
	const producer = "com.digitalarsenal.data-source.ephemeris-source-host@spacex-starlink"
	got, ok := Admit(producer, "OCM", "ephemeris-provider:spacex-starlink", "spacex-starlink")
	if !ok {
		t.Fatal("OCM from a hosted instance was not admitted")
	}
	if got.ProviderID != Provider || got.SourceName != "spacex-starlink" {
		t.Fatalf("admission = %+v", got)
	}
	for _, schema := range []string{"OMM.fbs", "CAT.fbs", "SPW"} {
		if _, ok := Admit(producer, schema, "other", "iss"); !ok {
			t.Fatalf("%s was not admitted", schema)
		}
	}
}

func TestAdmitSkipsEnvelopesAndNonInstances(t *testing.T) {
	const producer = "com.digitalarsenal.data-source.ephemeris-source-host@planet"
	if _, ok := Admit(producer, "NCD.fbs", "ephemeris-provider:planet", "planet"); ok {
		t.Fatal("NCD is a retriever envelope, not a builder input")
	}
	if _, ok := Admit(producer, "OCM.fbs", Provider, "planet"); ok {
		t.Fatal("copying a record that is already on catalog-inputs would loop")
	}
	if _, ok := Admit("com.digitalarsenal.data-source.ephemeris-source-host", "OCM.fbs", "p", "planet"); ok {
		t.Fatal("a module that is not an instance was admitted")
	}
	if name, ok := InstanceName(producer); !ok || name != "planet" {
		t.Fatalf("instance = %q %v", name, ok)
	}
}
