package truncate

import (
	"flag"
	"fmt"
	"io"
)

// RunCLI 是截断验收的命令行入口，供 cmd/truncverify 与 cmd/gofs truncate 共用。
// 全部闸门通过返回 0，否则返回 1；参数错误返回 2。
func RunCLI(w io.Writer, args []string) int {
	fs := flag.NewFlagSet("truncverify", flag.ContinueOnError)
	fs.SetOutput(w)
	outPath := fs.String("out", "artifacts/truncate-verify.json", "JSON 报告输出路径（传空串不写文件）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rep, err := RunAcceptance(DefaultOptions())
	if err != nil {
		fmt.Fprintf(w, "验收运行失败：%v\n", err)
		return 1
	}
	fmt.Fprint(w, FormatReport(rep))
	if *outPath != "" {
		if err := WriteJSON(rep, *outPath); err != nil {
			fmt.Fprintf(w, "JSON 报告写入失败：%v\n", err)
			return 1
		}
		fmt.Fprintf(w, "JSON 报告已写入 %s\n", *outPath)
	}
	if rep.Pass {
		return 0
	}
	return 1
}
