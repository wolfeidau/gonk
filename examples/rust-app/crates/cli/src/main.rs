fn main() {
    println!("{}", greeter::greet("gonk"));
}

#[cfg(test)]
mod tests {
    #[test]
    fn uses_workspace_greeter() {
        assert_eq!(greeter::greet("rust"), "hello, rust!");
    }
}
