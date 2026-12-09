package fs

import (
	"bufio"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
)

func TestParseInputConfigMap(t *testing.T) {
	input := `apiVersion: skupper.io/v2alpha1
kind: Site
metadata:
  name: public
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: link-tls
data:
  policy.yaml: |
    minVersion: "1.3"
`
	result := &InputFileResource{}
	err := ParseInput("west", bufio.NewReader(strings.NewReader(input)), result)
	assert.NilError(t, err)
	assert.Equal(t, len(result.Site), 1)
	assert.Equal(t, len(result.ConfigMap), 1)
	cm := result.ConfigMap[0]
	assert.Equal(t, cm.Name, "link-tls")
	assert.Equal(t, cm.Namespace, "west")
	assert.Equal(t, cm.Data["policy.yaml"], "minVersion: \"1.3\"\n")
}
