import { randomUUID } from 'node:crypto'
import { expect, test as base, type APIRequestContext } from '@playwright/test'

// Runs against a live stack that may hold other todos, so every test uses a unique title and cleans up.
const test = base.extend<{ title: string; controlTitle: string; personName: string }>({
  title: async ({ request }, use) => {
    const title = `e2e ${randomUUID()}`
    await use(title)
    await removeByTitle(request, title)
  },
  // For a second todo. Neither title contains the other, because names match on substrings.
  controlTitle: async ({ request }, use) => {
    const title = `e2e control ${randomUUID()}`
    await use(title)
    await removeByTitle(request, title)
  },
  // Does not contain a title, nor the other way round.
  personName: async ({ request }, use) => {
    const name = `e2e person ${randomUUID()}`
    await use(name)
    await removePersonByName(request, name)
  },
})

async function removeByTitle(request: APIRequestContext, title: string) {
  for (const archived of [false, true]) {
    const response = await request.get(`/api/todos?archived=${archived}`)
    if (!response.ok()) continue
    const todos: { id: number; text: string }[] = await response.json()
    for (const todo of todos.filter((t) => t.text === title)) await request.delete(`/api/todos/${todo.id}`)
  }
}

async function removePersonByName(request: APIRequestContext, name: string) {
  const response = await request.get('/api/people')
  if (!response.ok()) return
  const people: { id: number; name: string }[] = await response.json()
  for (const person of people.filter((p) => p.name === name)) await request.delete(`/api/people/${person.id}`)
}

test.beforeEach(async ({ page }) => {
  await page.goto('/')
})

test('create, complete and delete a todo', async ({ page, title }) => {
  await page.getByLabel('New todo').fill(title)
  await page.getByRole('button', { name: 'Add', exact: true }).click()
  const checkbox = page.getByRole('checkbox', { name: title })
  await expect(checkbox).not.toBeChecked()

  await checkbox.click()
  await expect(checkbox).toBeChecked()

  // Still there after a reload, so it was stored and not just shown.
  await page.reload()
  await expect(checkbox).toBeChecked()

  await page.getByRole('button', { name: `Delete ${title}` }).click()
  await expect(page.getByText(title)).toHaveCount(0)
})

test('a due date is stored, and overdue only while the todo is open', async ({ page, title }) => {
  await page.getByLabel('New todo').fill(title)
  await page.getByLabel('Due date').fill('2020-01-01')
  await page.getByRole('button', { name: 'Add', exact: true }).click()

  // Exact, because "Overdue 2020-01-01" also contains "due 2020-01-01".
  const item = page.getByRole('listitem').filter({ hasText: title })
  const overdue = item.getByText('Overdue 2020-01-01', { exact: true })
  await expect(overdue).toBeVisible()

  // Still there after a reload, so it was stored and not just shown.
  await page.reload()
  await expect(overdue).toBeVisible()

  await item.getByRole('checkbox', { name: title }).click()
  await expect(item.getByText('Due 2020-01-01', { exact: true })).toBeVisible()
  await expect(overdue).toHaveCount(0)
})

test('a todo with a due date is shown on that day in the calendar', async ({ page, title }) => {
  // The 15th of next month by the browser's clock, which the calendar also uses.
  const dueDate = await page.evaluate(() => {
    const now = new Date()
    // Date turns month 12 into January of the next year.
    const next = new Date(now.getFullYear(), now.getMonth() + 1, 1)
    return `${next.getFullYear()}-${String(next.getMonth() + 1).padStart(2, '0')}-15`
  })

  await page.getByLabel('New todo').fill(title)
  await page.getByLabel('Due date').fill(dueDate)
  await page.getByRole('button', { name: 'Add', exact: true }).click()
  const checkbox = page.getByRole('checkbox', { name: title })
  await expect(checkbox).toBeVisible()

  // After a reload the todo comes from the API.
  await page.reload()
  await page.getByRole('button', { name: 'Calendar', exact: true }).click()
  await page.getByRole('button', { name: 'Next month', exact: true }).click()
  await expect(page.getByRole('list', { name: `Due ${dueDate}`, exact: true })).toContainText(title)

  await page.getByRole('button', { name: 'List', exact: true }).click()
  await expect(checkbox).toBeVisible()
})

test('a completed todo is archived and can be reopened', async ({ page, request, title }) => {
  const created = await request.post('/api/todos', { data: { text: title } })
  expect(created.status()).toBe(201)
  expect((await created.json()).text).toBe(title)

  const checkbox = page.getByRole('checkbox', { name: title })
  await checkbox.click()

  // The background service archives it; the page finds out by polling.
  await expect(checkbox).toHaveCount(0, { timeout: 60_000 })

  await page.getByText(/^Archived/).click()
  const archived = page.getByRole('listitem').filter({ hasText: title })
  await archived.getByRole('button', { name: 'Reopen' }).click()
  await expect(checkbox).not.toBeChecked()
})

test('a pinned todo is not archived until it is unpinned', async ({ page, request, title, controlTitle }) => {
  // Waits for archiving twice.
  test.setTimeout(150_000)

  // The pinned todo is created and completed first, so it is due for archiving no later than the control todo.
  for (const name of [title, controlTitle]) {
    const created = await request.post('/api/todos', { data: { text: name } })
    expect(created.status()).toBe(201)
  }

  // Exact, because "Unpin X" also contains "pin X".
  const item = page.getByRole('listitem').filter({ hasText: title })
  await item.getByRole('button', { name: `Pin ${title}`, exact: true }).click()
  const mark = item.getByText('Pinned', { exact: true })
  await expect(mark).toBeVisible()

  // Still there after a reload, so it was stored and not just shown.
  await page.reload()
  await expect(mark).toBeVisible()

  const pinned = page.getByRole('checkbox', { name: title })
  const control = page.getByRole('checkbox', { name: controlTitle })
  await pinned.click()
  await expect(pinned).toBeChecked()
  await control.click()
  await expect(control).toBeChecked()

  // Once the control todo is archived, the background service has also had its chance to archive the pinned one.
  await expect(control).toHaveCount(0, { timeout: 60_000 })
  await expect(pinned).toBeVisible()
  await expect(pinned).toBeChecked()

  await item.getByRole('button', { name: `Unpin ${title}`, exact: true }).click()
  await expect(pinned).toHaveCount(0, { timeout: 60_000 })

  const response = await request.get('/api/todos?archived=true')
  expect(response.ok()).toBe(true)
  const archived: { text: string }[] = await response.json()
  expect(archived.map((t) => t.text)).toContain(title)
})

test('a todo is assigned to a new person and unassigned', async ({ page, request, title, personName }) => {
  const created = await request.post('/api/todos', { data: { text: title } })
  expect(created.status()).toBe(201)
  const { id }: { id: number } = await created.json()

  await page.getByLabel('New person').fill(personName)
  await page.getByRole('button', { name: 'Add person' }).click()
  const people = page.getByRole('region', { name: 'People' })
  await expect(people.getByText(personName, { exact: true })).toBeVisible()

  const select = page.getByRole('combobox', { name: `Assign ${title}` })
  const selected = select.locator('option:checked')
  await expect(selected).toHaveText('Unassigned')

  // Picks an option and waits for its request, because a reload could otherwise cancel it.
  const pick = async (label: string, action: 'assign' | 'unassign') => {
    const [response] = await Promise.all([
      page.waitForResponse((r) => new URL(r.url()).pathname === `/api/todos/${id}/${action}`),
      select.selectOption({ label }),
    ])
    expect(response.status()).toBe(204)
  }

  // Still there after each reload, so it was stored and not just shown.
  await pick(personName, 'assign')
  await page.reload()
  await expect(selected).toHaveText(personName)

  await pick('Unassigned', 'unassign')
  await page.reload()
  await expect(selected).toHaveText('Unassigned')
})
