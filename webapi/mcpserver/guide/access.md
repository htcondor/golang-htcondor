# Reaching this access point from outside

The answers below name what get_access_point_info reports in its own terms:
`command_line_client.install` and `.install_ssh` are the install scripts,
`ssh_gateway` the gateway's host and port, `idtokens.from_sign_in` whether
sign-in yields IDTOKENs, `oauth2.token_exchange_issuers` the outside issuers
token exchange accepts (each with its audience and identity domain),
`site_agents.install` the site agent's install script, `annexes` whether the
caller may launch annexes, and `connectors` the accounts they may connect.
A page named in parentheses, such as (user/tokens), is read with doc_page.
