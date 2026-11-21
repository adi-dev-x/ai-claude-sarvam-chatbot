package goagent

type TextAgent struct {
	Client string
	Tools  []GenericTool
}
type GenericTool struct {
	keytopic string

	description string

	executer string /// temp understand

}

func (cl *TextAgent) Initialiser(apiKey int) {

}
