package parity

import (
	"testing"

	"github.com/cyoda/cyoda-go/e2e/parity/client"
)

// RunModelPathEncoding checks that a model is addressed by its name, however
// the client percent-encodes it in the path: each segment is decoded exactly
// once. The client puts the given segment into the path as it stands.
func RunModelPathEncoding(t *testing.T, fixture BackendFixture) {
	for _, tc := range []struct{ name, importAs, useAs string }{
		{"enc:Order", "enc:Order", "enc%3AOrder"},
		{"enc/Order", "enc%2FOrder", "%65nc%2FOrder"},
		{"enc%2FItem", "enc%252FItem", "%65nc%252FItem"},
		{"enc100%", "enc100%25", "%65nc100%25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant := fixture.NewTenant(t)
			c := client.NewClient(fixture.BaseURL(), tenant.Token)

			if err := c.ImportModel(t, tc.importAs, 1, modelSampleDoc); err != nil {
				t.Fatalf("import as %s: %v", tc.importAs, err)
			}
			models, err := c.ListModels(t)
			if err != nil {
				t.Fatalf("ListModels: %v", err)
			}
			if len(models) != 1 || models[0].ModelName != tc.name {
				t.Fatalf("models after importing %s = %+v, want the one model %q", tc.importAs, models, tc.name)
			}
			if err := c.LockModel(t, tc.useAs, 1); err != nil {
				t.Fatalf("lock as %s: %v", tc.useAs, err)
			}
			if err := c.UnlockModel(t, tc.useAs, 1); err != nil {
				t.Fatalf("unlock as %s: %v", tc.useAs, err)
			}
			if err := c.DeleteModel(t, tc.useAs, 1); err != nil {
				t.Fatalf("delete as %s: %v", tc.useAs, err)
			}
			if models, err = c.ListModels(t); err != nil || len(models) != 0 {
				t.Errorf("models after deleting %s = %+v, %v; want none", tc.useAs, models, err)
			}
		})
	}
}
