// Copyright 2016-2025, Pulumi Corporation.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
)

func TestApplyJSONLogMode(t *testing.T) {
	t.Run("anything but true keeps the console encoder", func(t *testing.T) {
		for _, v := range []string{"", "True"} {
			t.Setenv("AGENT_JSON_LOG", v)
			assert.Equal(t, "console", applyJSONLogMode(zap.NewDevelopmentConfig()).Encoding, v)
		}
	})

	t.Run("true encodes JSON with the production keys", func(t *testing.T) {
		t.Setenv("AGENT_JSON_LOG", "true")
		zc := applyJSONLogMode(zap.NewDevelopmentConfig())
		assert.Equal(t, "json", zc.Encoding)
		assert.Equal(t, "level", zc.EncoderConfig.LevelKey)
		assert.Equal(t, "msg", zc.EncoderConfig.MessageKey)
	})
}
