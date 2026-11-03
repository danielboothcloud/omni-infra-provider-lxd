package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestDataDefaults(t *testing.T) {
	t.Parallel()

	d := Data{}.withDefaults()

	assert.Equal(t, "default", d.StoragePool)
	assert.Equal(t, []string{"default"}, d.Profiles)
}

func TestDataExplicitEmptyProfilesStayEmpty(t *testing.T) {
	t.Parallel()

	var d Data

	require.NoError(t, yaml.Unmarshal([]byte("profiles: []\n"), &d))

	assert.Empty(t, d.withDefaults().Profiles)
}

func TestDataUnmarshal(t *testing.T) {
	t.Parallel()

	var d Data

	require.NoError(t, yaml.Unmarshal([]byte(`
project: ops
cpu: 3
memory: 12288
disk_size: 30
network: ops-ovn
target: microcloud-node-1
name_prefix: ops-cp
`), &d))

	assert.Equal(t, Data{
		Project:    "ops",
		CPU:        3,
		MemoryMiB:  12288,
		DiskGiB:    30,
		Network:    "ops-ovn",
		Target:     "microcloud-node-1",
		NamePrefix: "ops-cp",
	}, d)
}

// TestSchemaNamePrefixMatchesValidate keeps the schema's limits in step with
// validateNamePrefix.
func TestSchemaNamePrefixMatchesValidate(t *testing.T) {
	t.Parallel()

	var schema struct {
		Properties map[string]struct {
			MaxLength int    `json:"maxLength"`
			Pattern   string `json:"pattern"`
		} `json:"properties"`
	}

	require.NoError(t, json.Unmarshal([]byte(Schema), &schema))

	prop, ok := schema.Properties["name_prefix"]
	require.True(t, ok)
	assert.Equal(t, maxNamePrefixLength, prop.MaxLength)
	assert.Equal(t, namePrefixPattern.String(), prop.Pattern)
}

func TestDataValidate(t *testing.T) {
	t.Parallel()

	valid := Data{Project: "ops", CPU: 2, MemoryMiB: 4096, DiskGiB: 20}.withDefaults()
	allowed := []string{"ops", "prod"}

	tests := []struct {
		name    string
		mutate  func(*Data)
		wantErr string
	}{
		{name: "valid", mutate: func(*Data) {}},
		{name: "missing project", mutate: func(d *Data) { d.Project = "" }, wantErr: "project is required"},
		{name: "project not allowed", mutate: func(d *Data) { d.Project = "default" }, wantErr: `project "default" is not in`},
		{name: "no cpu", mutate: func(d *Data) { d.CPU = 0 }, wantErr: "cpu must be at least 1"},
		{name: "low memory", mutate: func(d *Data) { d.MemoryMiB = 1024 }, wantErr: "memory must be at least 2048 MiB"},
		{name: "small disk", mutate: func(d *Data) { d.DiskGiB = 5 }, wantErr: "disk_size must be at least 10 GiB"},
		{
			name:    "no nic",
			mutate:  func(d *Data) { d.Profiles = []string{} },
			wantErr: "set network, or profiles with a NIC",
		},
		{
			name:   "no profiles but network",
			mutate: func(d *Data) { d.Profiles = []string{}; d.Network = "ops-ovn" },
		},
		{name: "name prefix", mutate: func(d *Data) { d.NamePrefix = "ops-control-plane" }},
		{name: "numeric name prefix", mutate: func(d *Data) { d.NamePrefix = "42" }},
		{name: "longest name prefix", mutate: func(d *Data) { d.NamePrefix = strings.Repeat("a", 58) }},
		{
			name:    "name prefix too long",
			mutate:  func(d *Data) { d.NamePrefix = strings.Repeat("a", 59) },
			wantErr: "name_prefix must be at most 58 characters",
		},
		{name: "upper-case name prefix", mutate: func(d *Data) { d.NamePrefix = "Ops" }, wantErr: "lower-case"},
		{name: "name prefix with dot", mutate: func(d *Data) { d.NamePrefix = "ops.cp" }, wantErr: "lower-case"},
		{name: "name prefix leading hyphen", mutate: func(d *Data) { d.NamePrefix = "-ops" }, wantErr: "hyphen"},
		{name: "name prefix trailing hyphen", mutate: func(d *Data) { d.NamePrefix = "ops-" }, wantErr: "hyphen"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			d := valid
			d.Profiles = append([]string(nil), valid.Profiles...)
			tt.mutate(&d)

			err := d.validate(allowed)
			if tt.wantErr == "" {
				assert.NoError(t, err)

				return
			}

			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}
