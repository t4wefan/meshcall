package conformance

func init() {
	ClientRuntimes = append(ClientRuntimes, ClientRuntime{
		Name: "arkts", Tests: "meshcall-arkts/tests",
	})
}
