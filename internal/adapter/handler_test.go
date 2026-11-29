package adapter

import (
	"strings"
	"testing"
)

// «портфоліо» is neuter in Ukrainian: «моє портфоліо», never «мій портфоліо».
func TestPickerIntroUkrainianGrammar(t *testing.T) {
	if strings.Contains(pickerIntro, "Мій портфоліо") {
		t.Errorf("pickerIntro: «портфоліо» is neuter — use «Моє портфоліо»")
	}
	if strings.Count(pickerIntro, "<a ") != strings.Count(pickerIntro, "</a>") {
		t.Errorf("pickerIntro: unbalanced <a> tags")
	}
}
