// One function per screenshot. Add the scenes for a new release here, and remove the ones that
// are no longer news. A scene calls shot(name) one time; `name` is the scene's key.
// The v0.5.0 scenes need the demo data of seed-demo.sh (mail on acme.dev, admin alerts, a demo certificate).
const dismissDonation = (page) => page.getByRole('button', { name: 'Maybe next time' }).click({ timeout: 2000 }).catch(() => {})

const route = (path, prepare) => async ({ page, shot, base, name }) => {
  await page.goto(base + path)
  await page.waitForTimeout(1500)
  await dismissDonation(page)
  if (prepare) await prepare(page)
  await shot(name)
}

// The id of a project of the first workspace, read with the page's session.
const projectId = (page, projectName) =>
  page.evaluate(async (projectName) => {
    const workspaces = await (await fetch('/api/v1/workspaces')).json()
    const workspace = (workspaces[0] ?? workspaces.workspaces[0]).id
    const projects = await (await fetch(`/api/v1/workspaces/${workspace}/projects`)).json()
    return projects.items.find((project) => project.name === projectName).id
  }, projectName)

const projectSettings = (projectName, section, prepare) => async ({ page, shot, base, name }) => {
  await page.goto(base + '/tasks')
  await dismissDonation(page)
  await page.goto(`${base}/tasks/projects/${await projectId(page, projectName)}/settings/${section}`)
  await page.waitForTimeout(1500)
  if (prepare) await prepare(page)
  await shot(name)
}

export const scenes = {
  // v0.5.0: Orbit Mail first
  'mail': route('/mail', async (page) => {
    await page.getByText('Can we move our workspace').click()
    await page.waitForTimeout(1000)
  }),
  'mail-label': route('/mail', async (page) => {
    await page.getByRole('navigation', { name: 'Mail folders' }).getByText('Customers').click()
    await page.waitForTimeout(1000)
  }),
  'mail-domain': route('/settings/mail/domains'), // the domain opens by itself
  'mail-providers': route('/settings/mail/providers'),
  'mail-sending': route('/settings/mail/sending'),
  'mail-mailboxes': route('/settings/mail/mailboxes'),
  'admin-mail-server': route('/admin/mail/server'),
  'admin-mail-certificate': route('/admin/mail/server', async (page) => {
    await page.getByText('Certificate', { exact: true }).first().scrollIntoViewIfNeeded()
    await page.waitForTimeout(400)
  }),
  'admin-mail-health': route('/admin/mail/server', async (page) => {
    await page.getByRole('button', { name: /Health/ }).first().click()
    await page.waitForTimeout(1500)
  }),
  'admin-mail-providers': route('/admin/mail/providers'),
  'admin-alerts': route('/admin/alerts'),
  'notifications': route('/tasks', async (page) => {
    await page.getByRole('button', { name: /^Activity/ }).click()
    await page.waitForTimeout(1200)
  }),
  'not-found': route('/roadmap-2027'),
  // last: the composer dock stays open on the next pages
  'mail-reply': route('/mail', async (page) => {
    await page.getByText('Partnership: Orbit for agencies').click()
    await page.waitForTimeout(1000)
    await page.getByRole('button', { name: /^Reply$/ }).first().click()
    await page.waitForTimeout(600)
    await page.keyboard.type('Hi Lukas,\n\nThanks for using Orbit! Tuesday at 10:00 works for us. I will send an invite.\n\nBest,\nOrbit Developer', { delay: 5 })
    await page.waitForTimeout(600)
  }),
  'mail-compose': route('/mail', async (page) => {
    await page.keyboard.press('c')
    await page.waitForTimeout(1000)
  }),
}
