package endpoint

// UseMetadataServer makes c ask the server at url for Google ID tokens.
func (c *Client) UseMetadataServer(url string) { c.google = newGoogleLogin(url) }
