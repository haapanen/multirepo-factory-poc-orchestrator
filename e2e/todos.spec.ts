import { randomUUID } from 'node:crypto'
import { expect, test as base, type APIRequestContext } from '@playwright/test'

// Runs against a live stack that may hold other todos, so every test uses a unique title and cleans up.
const test = base.extend<{ title: string }>({
  title: async ({ request }, use) => {
    const title = `e2e ${randomUUID()}`
    await use(title)
    await removeByTitle(request, title)
  },
})

async function removeByTitle(request: APIRequestContext, title: string) {
  for (const archived of [false, true]) {
    const response = await request.get(`/api/todos?archived=${archived}`)
    if (!response.ok()) continue
    const todos: { id: number; title: string }[] = await response.json()
    for (const todo of todos.filter((t) => t.title === title)) await request.delete(`/api/todos/${todo.id}`)
  }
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

test('a completed todo is archived and can be reopened', async ({ page, request, title }) => {
  const created = await request.post('/api/todos', { data: { title } })
  expect(created.status()).toBe(201)

  const checkbox = page.getByRole('checkbox', { name: title })
  await checkbox.click()

  // The background service archives it; the page finds out by polling.
  await expect(checkbox).toHaveCount(0, { timeout: 45_000 })

  await page.getByText(/^Archived/).click()
  const archived = page.getByRole('listitem').filter({ hasText: title })
  await archived.getByRole('button', { name: 'Reopen' }).click()
  await expect(checkbox).not.toBeChecked()
})
