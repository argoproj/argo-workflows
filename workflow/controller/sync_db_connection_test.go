package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/argoproj/argo-workflows/v4/config"
)

func TestDoesNeedDBConnection(t *testing.T) {
	cacheSeconds := int64(30)
	tests := []struct {
		name   string
		config *config.SyncConfig
		want   bool
	}{
		{name: "no synchronization config", config: nil, want: false},
		{name: "limit cache only", config: &config.SyncConfig{SemaphoreLimitCacheSeconds: &cacheSeconds}, want: false},
		{name: "postgresql", config: &config.SyncConfig{DBConfig: config.DBConfig{PostgreSQL: &config.PostgreSQLConfig{}}}, want: true},
		{name: "mysql", config: &config.SyncConfig{DBConfig: config.DBConfig{MySQL: &config.MySQLConfig{}}}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, doesNeedDBConnection(tt.config))
		})
	}
}
