// Page navigation in one place (the page tests replace it: jsdom cannot navigate).
export const go = {
  replace(url: string): void {
    location.replace(url);
  },
  assign(url: string): void {
    location.assign(url);
  },
};
