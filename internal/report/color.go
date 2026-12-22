package report

// style is an SGR parameter from the 16-color ANSI set, which reads on
// dark and light terminals alike.
type style string

const (
	bold   style = "1"
	dim    style = "2"
	red    style = "31"
	green  style = "32"
	yellow style = "33"
	cyan   style = "36"
)

// paint wraps s in the styles when color is on. write turns esc into the
// escape sequence.
func (p *printer) paint(s string, ss ...style) string {
	if !p.o.Color || s == "" || len(ss) == 0 {
		return s
	}
	code := string(ss[0])
	for _, x := range ss[1:] {
		code += ";" + string(x)
	}
	return p.esc + code + "m" + s + p.esc + "0m"
}
