package tests

import (
	"testing"

	"github.com/MoeForge/moejs"
	"github.com/stretchr/testify/require"
)

func TestFinalSigmaBMPScan(t *testing.T) {
	rt := moejs.NewRuntime(moejs.Options{})
	s, err := moejs.CompileScript("sigma_scan.js", `(() => {
  const cased = [], ignored = [];
  for (let i = 0; i <= 65535; i++) {
    const x = String.fromCharCode(i);
    if (/\p{Case_Ignorable}/u.test(x)) {
      if (("ΑΣ" + x + "Α").toLowerCase()[1] !== "σ") ignored.push(i.toString(16));
    } else if (/\p{Cased}/u.test(x)) {
      if (!(x + "Σ").toLowerCase().endsWith("ς")) cased.push(i.toString(16));
    }
  }
  return JSON.stringify([cased.length, cased.slice(0, 10), ignored.length, ignored.slice(0, 10)]);
})()`)
	require.NoError(t, err)
	out, err := rt.RunScript(s)
	require.NoError(t, err)
	require.Equal(t, `[0,[],0,[]]`, out.String())
}
