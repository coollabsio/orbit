/** Orbit opens on the start page once per page load, and only when it opens on Home (`/`): a link to another page,
 *  or a later click on Home, keeps the page. The shell marks the decision as soon as it shows another page. */
let decided = false

export const startPageDecided = () => decided

export function decideStartPage() {
  decided = true
}
