const { test, expect } = require('@playwright/test')
const proxyquire = require('proxyquire').noCallThru()
const sinon = require('sinon')

const mockElectron = require('./mocks/electron')

// Hosts an SDN Desktop menu may send someone to. The desktop began as an
// upstream IPFS Desktop mirror whose Help menu pointed at ipfs.io and the
// ipfs-shipyard repositories; 82640e4b moved it to SDN.
const SDN_HOSTS = new Set(['spacedatanetwork.org'])

/**
 * Build the application menu the way the app does, with every collaborator
 * stubbed, and return the template it handed to Electron plus the URLs
 * opened by clicking every item that has a click handler.
 */
async function buildMenu ({ isMac }) {
  const electron = mockElectron()
  electron.app.name = 'Space Data Network'
  electron.Menu = {
    buildFromTemplate: sinon.stub().callsFake((template) => template),
    setApplicationMenu: sinon.spy()
  }
  electron.shell = { openExternal: sinon.stub().resolves() }

  const setupAppMenu = proxyquire('../../src/app-menu', {
    electron,
    './common/logger': { info () {}, warn () {}, error () {}, debug () {}, logsPath: '' },
    './common/consts': { IS_MAC: isMac }
  })

  const actions = {
    openDashboard: sinon.spy(),
    restartNode: sinon.spy(),
    showLogs: sinon.spy(),
    showRecoveryPhrase: sinon.spy()
  }
  setupAppMenu(actions)

  expect(electron.Menu.setApplicationMenu.calledOnce).toBe(true)
  const template = electron.Menu.setApplicationMenu.firstCall.args[0]

  const items = []
  const walk = (entries) => {
    for (const entry of entries) {
      items.push(entry)
      if (Array.isArray(entry.submenu)) walk(entry.submenu)
    }
  }
  walk(template)

  for (const item of items) {
    if (typeof item.click === 'function') item.click()
  }
  // Let the openExternal promises settle so a rejected one would surface.
  await new Promise((resolve) => setImmediate(resolve))

  const opened = electron.shell.openExternal.getCalls().map((call) => call.args[0])
  return { electron, template, items, opened, actions }
}

for (const isMac of [true, false]) {
  test.describe(`the application menu (${isMac ? 'macOS' : 'Windows/Linux'})`, () => {
    test('opens only SDN links, over https', async () => {
      const { opened } = await buildMenu({ isMac })

      expect(opened.length).toBeGreaterThan(0)
      for (const href of opened) {
        const url = new URL(href)
        expect(url.protocol, href).toBe('https:')
        expect(SDN_HOSTS.has(url.hostname), `${href} is not an SDN link`).toBe(true)
        expect(href).not.toMatch(/ipfs\.(io|tech)|ipfs-shipyard|github\.com\/ipfs/i)
      }
    })

    test('Help carries the Space Data Network documentation link', async () => {
      const { electron, template } = await buildMenu({ isMac })

      const help = template.find((entry) => entry.role === 'help')
      expect(help, 'the menu has no Help menu').toBeTruthy()

      const docs = help.submenu.find((entry) => /space data network documentation/i.test(entry.label || ''))
      expect(docs, 'Help has no Space Data Network documentation item').toBeTruthy()

      electron.shell.openExternal.resetHistory()
      docs.click()
      expect(electron.shell.openExternal.calledOnce).toBe(true)
      const url = new URL(electron.shell.openExternal.firstCall.args[0])
      expect(url.protocol).toBe('https:')
      expect(url.hostname).toBe('spacedatanetwork.org')
      expect(url.pathname).toMatch(/^\/docs\b/)
    })

    test('the node actions stay wired to the app, not to links', async () => {
      const { actions, items } = await buildMenu({ isMac })

      for (const [name, label] of [
        ['openDashboard', 'Open dashboard'],
        ['restartNode', 'Restart node'],
        ['showLogs', 'Show logs'],
        ['showRecoveryPhrase', 'Show recovery phrase']
      ]) {
        const item = items.find((entry) => entry.label === label)
        expect(item, `the menu has no "${label}" item`).toBeTruthy()
        expect(item.click).toBe(actions[name])
        expect(actions[name].calledOnce).toBe(true)
      }
    })
  })
}
