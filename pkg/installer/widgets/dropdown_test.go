package widgets

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDropDownOnSelect(t *testing.T) {
	expected := errors.New("selection failed")
	called := false
	dropdown := &DropDown{
		OnSelect: func() error {
			called = true
			return expected
		},
	}

	err := dropdown.onSelect()

	assert.True(t, called)
	assert.ErrorIs(t, err, expected)
}

func TestDropDownInputOffset(t *testing.T) {
	testCases := []struct {
		name    string
		content string
		want    int
	}{
		{
			name:    "long label pushes the selector past the label",
			content: "Longhorn default disk",
			want:    len("Longhorn default disk") + 1,
		},
		{
			name:    "short label retains the standard selector alignment",
			content: "Role",
			want:    20,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			dropdown := &DropDown{
				Panel: &Panel{Content: testCase.content},
			}

			assert.Equal(t, testCase.want, dropdown.inputOffset())
		})
	}
}
