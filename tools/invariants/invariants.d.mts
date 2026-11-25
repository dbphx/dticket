export declare const INVARIANTS_FILE: string;
export interface Invariant { name: string; sql: string }
export declare function parseInvariants(src: string): Invariant[];
export declare function loadInvariants(): Invariant[];
export declare function invariantsUnionSql(list?: Invariant[]): string;
