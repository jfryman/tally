# Signing in to GitHub as a GitHub App

**Make an App of your own, and keep it private.** Whoever holds an App's
private key can read everywhere that App is installed. One App shared by two
people, or by home and work, lets each read the other's repositories. A private
App can be installed only on the account that owns it
([GitHub][private]). tally makes private Apps only.

Why an App instead of a token: a token ends after months, or never, and somebody
has to replace it by hand. With an App, tally makes its own tokens. Each lives
[one hour][token], can only read, and is renewed before it ends. The one thing
left to look after is the App's private key.

`token_file` and `token_env` keep working. tally reads the file again on every
request, so another program may renew the token in it.

## 1. Create the App

On a machine with a browser, or one that your browser can reach:

```sh
# the key goes to a file (mode 0600, never overwritten)
tally github-app create --owner sam-gh --key-file ./github-app.pem

# or straight into a secret store, without a file: the command gets JSON on its input
tally github-app create --owner sam-gh -- bao kv put secret/tally/github-app -
```

Open the address it prints, in a browser that is signed in to GitHub:

1. **Go to GitHub**, then **Create GitHub App**. Name, rights and the rest are filled in.
2. GitHub asks where to install it. Choose the repositories, then **Install**.

The command stores the key between the two steps, waits for the installation,
tries one login and prints the lines for tally's config. The key is never on the
screen. This is GitHub's [manifest flow][manifest].

| | |
|---|---|
| What the command gets | `{"app_id": "…", "private_key": "…"}`; after the installation a second time, with `installation_id` added. Every value is a string |
| Rights | read on metadata, issues and pull requests. `--also-read actions,statuses` adds more for other readers of the same App, always read-only. No webhook, no events |
| Another machine | `--listen 0.0.0.0:8765 --public-url http://that-machine:8765`. Over plain http, somebody listening on the network could take GitHub's one-time code. Use https or a tunnel (`ssh -L 8765:127.0.0.1:8765 that-machine`) if you don't trust it |
| Storing failed | leave the program running, it holds the only copy. Fix the cause and reload the page |
| GitHub Enterprise Server | `--github-url https://HOST --api-url https://HOST/api/v3`; in the config `url: https://HOST/api/v3`. Not tried |

## 2. Tell tally

```yaml
sources:
  - name: github
    kind: github
    owners: [sam-gh]
    app:
      id: "123456"
      key_file: /secrets/github-app/private_key
      # installation_id: "7890"   # only when the App is installed more than once
```

`tally github-app show --id 123456 --key-file FILE` prints the App's rights and
where it is installed. It warns if the App may do more than read, or is installed
on an account that isn't its owner's.

## For an organization

Add `--org`: `tally github-app create --owner acme --org …`.

- **Who may create it:** an organization owner, or somebody whom an owner allowed
  to [manage all the organization's Apps][managers] ([GitHub][register]).
- **Who may install it:** managing Apps doesn't include installing them
  ([GitHub][managers]). Organization owners can. Repository admins can too, on
  their own repositories, because this App asks for repository rights only,
  unless an owner [turned that off][restrict].
- **You are neither:** have an owner run step 1 with you. Don't make the App under
  your own account instead: a private App can't be installed on the organization,
  and a public one is what the first lines warn about.
- **Choose the repositories** rather than "All repositories" if tally should see
  only some of them.
- Your employer decides whether its data may be in your tally at all. Run a
  separate tally, with a separate App and database, for work.

## Other readers: External Secrets as the example

A program that wants a token in a file doesn't need to know about Apps.
[External Secrets][eso] makes the tokens and keeps a Kubernetes Secret up to
date, and the program never sees the private key. The program has to read the
file again now and then, as tally does. This also works for tally itself, with
`token_file`.

Put `app_id`, `installation_id` and `private_key` in a Secret `github-app` in the
program's namespace (the command above stored exactly these fields), then:

```yaml
apiVersion: generators.external-secrets.io/v1alpha1
kind: GithubAccessToken
metadata:
  name: github-app
spec:
  appIDRef: {name: github-app, key: app_id}
  installIDRef: {name: github-app, key: installation_id}
  permissions: {metadata: read, issues: read, pull_requests: read}   # what this reader needs
  auth:
    privateKey:
      secretRef: {name: github-app, key: private_key}
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: github-token
spec:
  refreshInterval: 20m   # tokens live 60 minutes: two renewals may fail before a reader notices
  target:
    name: github-token   # key: token
  dataFrom:
    - sourceRef:
        generatorRef:
          apiVersion: generators.external-secrets.io/v1alpha1
          kind: GithubAccessToken
          name: github-app
```

Mount the Secret as a directory, not with `subPath`: Kubernetes never updates a
`subPath` file. When renewal fails, the Secret keeps the last token, which ends
within the hour. Alert on the ExternalSecret not being ready
(`externalsecret_status_condition`).

## The key

- It has no end date, and [GitHub makes new ones only on its website][keys]: there
  is no API for it. Rotate it by hand, say once a year: App settings, Credentials,
  **New key**, put it where the old one is, check with `github-app show`, delete
  the old key. Both work until then, and tally needs no restart.
- If it leaks, delete it in the App's settings at once (make a new one first,
  GitHub wants at least one). Tokens that were made with it end within the hour.
- The creation answer also holds a client secret and a webhook secret. tally drops both.

[private]: https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/making-a-github-app-public-or-private
[register]: https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app
[managers]: https://docs.github.com/en/organizations/managing-programmatic-access-to-your-organization/adding-and-removing-github-app-managers-in-your-organization
[restrict]: https://docs.github.com/en/organizations/managing-programmatic-access-to-your-organization/limiting-oauth-app-and-github-app-access-requests
[manifest]: https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest
[token]: https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app
[keys]: https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/managing-private-keys-for-github-apps
[eso]: https://external-secrets.io/latest/api/generator/github/
