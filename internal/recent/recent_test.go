package recent

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

func TestKeysCountForFiveMinutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var k Keys
		if k.Seen("1") || !k.Mark("1") {
			t.Fatal("a new key is known already")
		}
		time.Sleep(window - time.Second)
		if !k.Seen("1") || k.Mark("1") {
			t.Error("the key is forgotten within the window")
		}
		time.Sleep(time.Second)
		if k.Seen("1") || !k.Mark("1") {
			t.Error("the key is known after the window: a second look must not have made it longer")
		}
		k.Forget("1")
		if !k.Mark("1") {
			t.Error("a forgotten key is known")
		}
	})
}

func TestOldKeysGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var k Keys
		for i := range sweepAt {
			k.Mark(fmt.Sprint(i))
		}
		time.Sleep(window)
		k.Mark("new")
		if len(k.at) != 1 {
			t.Errorf("%d keys are kept, want the new one alone", len(k.at))
		}
	})
}
